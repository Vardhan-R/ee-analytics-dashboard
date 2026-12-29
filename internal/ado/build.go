package ado

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"ee-analytics/internal/httpx"
)

// BuildDefinition is a pipeline definition.
type BuildDefinition struct {
	ID           int
	Name, Path   string
	YAMLFilename string // only from GetBuildDefinition
	RepositoryID string // only from GetBuildDefinition
}

type wireDefinition struct {
	ID      int    `json:"id"`
	Name    string `json:"name"`
	Path    string `json:"path"`
	Process struct {
		YAMLFilename string `json:"yamlFilename"`
	} `json:"process"`
	Repository struct {
		ID string `json:"id"`
	} `json:"repository"`
}

func (w wireDefinition) export() BuildDefinition {
	return BuildDefinition{ID: w.ID, Name: w.Name, Path: w.Path, YAMLFilename: w.Process.YAMLFilename, RepositoryID: w.Repository.ID}
}

// ListBuildDefinitions follows continuation tokens through every pipeline
// definition of the project and calls fn once per non-empty page; it stops on
// the first fn error and returns it unchanged.
func (c *Client) ListBuildDefinitions(ctx context.Context, fn func(page []BuildDefinition) error) error {
	q := url.Values{"$top": {strconv.Itoa(c.pageSize)}}
	return tokenPages(ctx, c, "list build definitions", c.projectURL+"/_apis/build/definitions", q, wireDefinition.export, fn)
}

// GetBuildDefinition fetches one definition including its YAML file name and
// repository.
func (c *Client) GetBuildDefinition(ctx context.Context, id int) (*BuildDefinition, error) {
	seg, err := decimal("build definition id", int64(id))
	if err != nil {
		return nil, err
	}
	var out wireDefinition
	if _, err := c.get(ctx, c.projectURL+"/_apis/build/definitions/"+seg, nil, &out); err != nil {
		return nil, fmt.Errorf("ado: get build definition %d: %w", id, err)
	}
	def := out.export()
	return &def, nil
}

// Build is one pipeline run.
type Build struct {
	ID                               int64
	DefinitionID                     int
	DefinitionName                   string
	Reason, Status, Result           string
	SourceBranch, SourceVersion      string // for PR runs: refs/pull/N/merge and the merge commit
	RepositoryID                     string
	QueueTime, StartTime, FinishTime *time.Time
	PRNumber                         int64  // from triggerInfo["pr.number"] or refs/pull/N/merge; 0 if not a PR run
	PRSourceBranch, PRTargetBranch   string // from parameters JSON when present
}

// buildParams picks the pull-request keys out of a build's "parameters",
// which the service serialises as a JSON document inside a JSON string.
type buildParams struct {
	Source scalar `json:"system.pullRequest.sourceBranch"`
	Target scalar `json:"system.pullRequest.targetBranch"`
	PRID   scalar `json:"system.pullRequest.pullRequestId"`
}

func (p *buildParams) UnmarshalJSON(b []byte) error {
	var doc string
	if len(b) > 0 && b[0] == '"' && json.Unmarshal(b, &doc) == nil {
		b = []byte(doc)
	}
	type plain buildParams
	var v plain
	if json.Unmarshal(b, &v) == nil { // malformed parameters are not worth failing a page of builds
		*p = buildParams(v)
	}
	return nil
}

type wireBuild struct {
	ID            int64     `json:"id"`
	Status        string    `json:"status"`
	Result        string    `json:"result"`
	Reason        string    `json:"reason"`
	SourceBranch  string    `json:"sourceBranch"`
	SourceVersion string    `json:"sourceVersion"`
	QueueTime     timestamp `json:"queueTime"`
	StartTime     timestamp `json:"startTime"`
	FinishTime    timestamp `json:"finishTime"`
	Definition    struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	} `json:"definition"`
	Repository struct {
		ID string `json:"id"`
	} `json:"repository"`
	TriggerInfo struct {
		PRNumber scalar `json:"pr.number"`
	} `json:"triggerInfo"`
	Parameters buildParams `json:"parameters"`
}

func (w wireBuild) export() Build {
	return Build{
		ID: w.ID, DefinitionID: w.Definition.ID, DefinitionName: w.Definition.Name,
		Reason: w.Reason, Status: w.Status, Result: w.Result,
		SourceBranch: w.SourceBranch, SourceVersion: w.SourceVersion, RepositoryID: w.Repository.ID,
		QueueTime: w.QueueTime.ptr(), StartTime: w.StartTime.ptr(), FinishTime: w.FinishTime.ptr(),
		PRNumber: w.prNumber(), PRSourceBranch: string(w.Parameters.Source), PRTargetBranch: string(w.Parameters.Target),
	}
}

// prNumber reads the pull request a run was built for: triggerInfo first, then
// the refs/pull/N/merge source branch, then the queue-time parameters.
func (w wireBuild) prNumber() int64 {
	if n, ok := w.TriggerInfo.PRNumber.int(); ok && n > 0 {
		return n
	}
	if rest, ok := strings.CutPrefix(w.SourceBranch, "refs/pull/"); ok {
		id, _, _ := strings.Cut(rest, "/")
		if n, err := strconv.ParseInt(id, 10, 64); err == nil && n > 0 {
			return n
		}
	}
	if n, ok := w.Parameters.PRID.int(); ok && n > 0 {
		return n
	}
	return 0
}

// BuildQuery filters ListBuilds; zero-valued fields are not sent.
type BuildQuery struct {
	DefinitionIDs                            []int
	RepositoryID                             string
	ReasonFilter, ResultFilter, StatusFilter string
	MinTime, MaxTime                         *time.Time // bounds on the finish time
}

// ListBuilds follows continuation tokens through the matching builds, most
// recently finished first, and calls fn once per non-empty page; it stops on
// the first fn error and returns it unchanged. MinTime and MaxTime are sent in
// whole seconds, rounded outwards.
func (c *Client) ListBuilds(ctx context.Context, q BuildQuery, fn func(page []Build) error) error {
	v := url.Values{"queryOrder": {"finishTimeDescending"}, "$top": {strconv.Itoa(c.pageSize)}}
	if len(q.DefinitionIDs) > 0 {
		ids := make([]string, len(q.DefinitionIDs))
		for i, id := range q.DefinitionIDs {
			ids[i] = strconv.Itoa(id)
		}
		v.Set("definitions", strings.Join(ids, ","))
	}
	if q.RepositoryID != "" {
		v.Set("repositoryId", q.RepositoryID)
		v.Set("repositoryType", "TfsGit")
	}
	for name, val := range map[string]string{"reasonFilter": q.ReasonFilter, "resultFilter": q.ResultFilter, "statusFilter": q.StatusFilter} {
		if val != "" {
			v.Set(name, val)
		}
	}
	if q.MinTime != nil {
		v.Set("minTime", lowerBound(*q.MinTime))
	}
	if q.MaxTime != nil {
		v.Set("maxTime", upperBound(*q.MaxTime))
	}
	return tokenPages(ctx, c, "list builds", c.projectURL+"/_apis/build/builds", v, wireBuild.export, fn)
}

// buildURL builds a URL below one build.
func (c *Client) buildURL(buildID int64, resource string) (string, error) {
	id, err := decimal("build id", buildID)
	if err != nil {
		return "", err
	}
	return c.projectURL + "/_apis/build/builds/" + id + "/" + resource, nil
}

// Artifact is something a build published.
type Artifact struct {
	ID          int64
	Name, Type  string // Type is "Container", "PipelineArtifact", …
	ContainerID int64  // parsed from resource.data "#/<id>/<name>" for Container artifacts, else 0
	Size        int64
}

type wireArtifact struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Resource struct {
		Type       string `json:"type"`
		Data       scalar `json:"data"`
		Properties struct {
			Size scalar `json:"artifactsize"`
		} `json:"properties"`
	} `json:"resource"`
}

func (w wireArtifact) export() Artifact {
	a := Artifact{ID: w.ID, Name: w.Name, Type: w.Resource.Type}
	a.Size, _ = w.Resource.Properties.Size.int()
	if rest, ok := strings.CutPrefix(string(w.Resource.Data), "#/"); ok && strings.EqualFold(a.Type, "Container") {
		id, _, _ := strings.Cut(rest, "/")
		if n, err := strconv.ParseInt(id, 10, 64); err == nil && n > 0 {
			a.ContainerID = n
		}
	}
	return a
}

// ListArtifacts returns the artifacts of a build. The endpoint is not paginated.
func (c *Client) ListArtifacts(ctx context.Context, buildID int64) ([]Artifact, error) {
	u, err := c.buildURL(buildID, "artifacts")
	if err != nil {
		return nil, err
	}
	var out listOf[wireArtifact]
	if _, err := c.get(ctx, u, nil, &out); err != nil {
		return nil, fmt.Errorf("ado: list artifacts of build %d: %w", buildID, err)
	}
	return mapSlice(out.Value, wireArtifact.export), nil
}

// ContainerItem is a file or folder inside a build artifact container.
type ContainerItem struct {
	Path   string
	IsFile bool
	Length int64
}

type wireContainerItem struct {
	ItemType string `json:"itemType"`
	Path     string `json:"path"`
	Length   int64  `json:"fileLength"`
}

func (w wireContainerItem) export() ContainerItem {
	return ContainerItem{Path: w.Path, IsFile: strings.EqualFold(w.ItemType, "file"), Length: w.Length}
}

// containerURL is the organisation-scoped address of a file container.
func (c *Client) containerURL(containerID int64) (string, error) {
	id, err := decimal("container id", containerID)
	if err != nil {
		return "", err
	}
	return c.orgURL + "/_apis/resources/Containers/" + id, nil
}

// ListContainerItems lists, recursively, the files and folders below itemPath
// (normally the artifact name) in a container; "" lists the whole container.
// The endpoint is not paginated.
func (c *Client) ListContainerItems(ctx context.Context, containerID int64, itemPath string) ([]ContainerItem, error) {
	u, err := c.containerURL(containerID)
	if err != nil {
		return nil, err
	}
	q := url.Values{"isShallow": {"false"}, "api-version": {containerAPIVersion}}
	if itemPath != "" {
		q.Set("itemPath", itemPath)
	}
	var out listOf[wireContainerItem]
	if _, err := c.get(ctx, u, q, &out); err != nil {
		return nil, fmt.Errorf("ado: list items of container %d: %w", containerID, err)
	}
	return mapSlice(out.Value, wireContainerItem.export), nil
}

// GetContainerFile downloads one file (gunzipping when gzip magic is present)
// and fails if it exceeds maxBytes.
//
// The service stores container files gzip-compressed and usually returns them
// that way without a Content-Encoding header, so one gzip layer is removed
// whenever the body starts with the gzip magic bytes. The limit applies to the
// decompressed size; exceeding it yields an error wrapping httpx.ErrTooLarge.
func (c *Client) GetContainerFile(ctx context.Context, containerID int64, itemPath string, maxBytes int64) ([]byte, error) {
	u, err := c.containerURL(containerID)
	switch {
	case err != nil:
		return nil, err
	case itemPath == "":
		return nil, errors.New("ado: container file path is required")
	case maxBytes <= 0:
		return nil, errors.New("ado: maxBytes must be positive")
	}
	fail := func(err error) ([]byte, error) {
		return nil, fmt.Errorf("ado: download file from container %d: %w", containerID, err)
	}
	q := url.Values{"itemPath": {itemPath}, "api-version": {containerAPIVersion}}
	body, _, err := c.http.GetBytes(ctx, u, q, "application/octet-stream")
	if err != nil {
		return fail(err)
	}
	if len(body) >= 2 && body[0] == 0x1f && body[1] == 0x8b {
		zr, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return fail(fmt.Errorf("gunzip: %w", err))
		}
		// Read at most one byte past the limit: enough to detect an oversized
		// payload without inflating all of it.
		if body, err = io.ReadAll(io.LimitReader(zr, maxBytes+min(1, math.MaxInt64-maxBytes))); err != nil {
			return fail(fmt.Errorf("gunzip: %w", err))
		}
	}
	if int64(len(body)) > maxBytes {
		return fail(fmt.Errorf("%w (limit %d bytes after decompression)", httpx.ErrTooLarge, maxBytes))
	}
	return body, nil
}

// TimelineRecord is one stage, job or task of a build's timeline.
type TimelineRecord struct {
	ID, ParentID, Type, Name, State, Result string
	TaskName, TaskVersion                   string
	LogID                                   int
	StartTime, FinishTime                   *time.Time
}

type wireRecord struct {
	ID         string    `json:"id"`
	ParentID   string    `json:"parentId"`
	Type       string    `json:"type"`
	Name       string    `json:"name"`
	State      string    `json:"state"`
	Result     string    `json:"result"`
	StartTime  timestamp `json:"startTime"`
	FinishTime timestamp `json:"finishTime"`
	Log        *struct {
		ID int `json:"id"`
	} `json:"log"`
	Task *struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"task"`
}

func (w wireRecord) export() TimelineRecord {
	r := TimelineRecord{
		ID: w.ID, ParentID: w.ParentID, Type: w.Type, Name: w.Name, State: w.State, Result: w.Result,
		StartTime: w.StartTime.ptr(), FinishTime: w.FinishTime.ptr(),
	}
	if w.Log != nil {
		r.LogID = w.Log.ID
	}
	if w.Task != nil {
		r.TaskName, r.TaskVersion = w.Task.Name, w.Task.Version
	}
	return r
}

// GetTimeline returns the timeline records of a build. Very old builds answer
// 204 or an empty body once their timeline is purged; that yields an empty
// slice, not an error.
func (c *Client) GetTimeline(ctx context.Context, buildID int64) ([]TimelineRecord, error) {
	u, err := c.buildURL(buildID, "timeline")
	if err != nil {
		return nil, err
	}
	fail := func(err error) ([]TimelineRecord, error) {
		return nil, fmt.Errorf("ado: get timeline of build %d: %w", buildID, err)
	}
	// httpx.GetJSON cannot decode an empty body, so this endpoint decodes itself.
	resp, err := c.http.Do(ctx, httpx.Request{URL: u, Query: url.Values{"api-version": {apiVersion}}})
	if err != nil {
		return fail(err)
	}
	var out struct {
		Records []wireRecord `json:"records"`
	}
	if len(bytes.TrimSpace(resp.Body)) > 0 {
		if ct := resp.Header.Get("Content-Type"); ct != "" && !strings.Contains(ct, "json") {
			// Same rule as httpx: a 2xx sign-in page means the credentials were not accepted.
			return fail(&httpx.StatusError{
				Service: c.http.Name(), Method: http.MethodGet, URL: u, Status: resp.Status,
				Snippet: "unexpected content type " + ct + " (expected JSON; credentials may be invalid or expired)",
			})
		}
		if err := json.Unmarshal(resp.Body, &out); err != nil {
			return fail(fmt.Errorf("decode: %w", err))
		}
	}
	return mapSlice(out.Records, wireRecord.export), nil
}
