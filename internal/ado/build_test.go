package ado

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"ee-analytics/internal/httpx"
)

// queriesOf returns the query of every recorded call.
func queriesOf(rec *recorder) (qs []url.Values) {
	for _, c := range rec.all() {
		qs = append(qs, c.Query)
	}
	return qs
}

func TestListBuildDefinitions(t *testing.T) {
	const path = devAPI + "/build/definitions"
	handler := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		switch r.URL.Query().Get("continuationToken") {
		case "":
			w.Header().Set("X-MS-ContinuationToken", "svc-ci 2+/=")
			writeJSON(w, `{"count":2,"value":[{"id":1,"name":"a","path":"\\","revision":3,"queueStatus":"enabled"},{"id":2,"name":"b","path":"\\team","revision":1,"queueStatus":"paused"}]}`)
		case "svc-ci 2+/=":
			w.Header().Set("X-MS-ContinuationToken", "t2")
			writeJSON(w, `{"count":0,"value":[]}`) // an empty page may still carry a token
		case "t2":
			writeJSON(w, `{"count":1,"value":[{"id":3,"name":"c","path":"\\team\\sub"}]}`)
		default:
			t.Errorf("unexpected continuation token %q", r.URL.Query().Get("continuationToken"))
		}
	}
	c, rec := newClient(t, devOrg, 2, handler)
	var pages [][]BuildDefinition
	err := c.ListBuildDefinitions(ctx, func(page []BuildDefinition) error {
		pages = append(pages, page)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	assertEqual(t, "pages", pages, [][]BuildDefinition{
		{{ID: 1, Name: "a", Path: `\`}, {ID: 2, Name: "b", Path: `\team`}},
		{{ID: 3, Name: "c", Path: `\team\sub`}},
	})
	assertEqual(t, "queries", queriesOf(rec), []url.Values{
		{"api-version": {"7.1"}, "$top": {"2"}},
		{"api-version": {"7.1"}, "$top": {"2"}, "continuationToken": {"svc-ci 2+/="}},
		{"api-version": {"7.1"}, "$top": {"2"}, "continuationToken": {"t2"}},
	})

	c, rec = newClient(t, devOrg, 2, handler)
	stop := errors.New("stop")
	if err := c.ListBuildDefinitions(ctx, func([]BuildDefinition) error { return stop }); err != stop || len(rec.all()) != 1 {
		t.Errorf("callback error: got %v after %d requests; want the callback error after 1", err, len(rec.all()))
	}

	c, rec = newClient(t, devOrg, 2, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-MS-ContinuationToken", "stuck")
		writeJSON(w, `{"count":1,"value":[{"id":1,"name":"a"}]}`)
	})
	if err := c.ListBuildDefinitions(ctx, func([]BuildDefinition) error { return nil }); err == nil || len(rec.all()) != 2 {
		t.Errorf("repeating token: got %v after %d requests; want an error after 2", err, len(rec.all()))
	}
}

func TestGetBuildDefinition(t *testing.T) {
	const body = `{"id":7,"name":"svc-ci","path":"\\team","revision":12,"queueStatus":"enabled","description":"CONFIDENTIAL",
	  "process":{"yamlFilename":"/azure-pipelines.yml","type":2},
	  "repository":{"id":"repo-guid-1","name":"svc","defaultBranch":"refs/heads/main","type":"TfsGit"}}`
	c, rec := newClient(t, devOrg, 0, serve(map[string]string{devAPI + "/build/definitions/7": body}))
	got, err := c.GetBuildDefinition(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	assertEqual(t, "definition", *got, BuildDefinition{ID: 7, Name: "svc-ci", Path: `\team`, YAMLFilename: "/azure-pipelines.yml", RepositoryID: "repo-guid-1"})
	assertNoSecret(t, body, got)
	assertEqual(t, "queries", queriesOf(rec), []url.Values{{"api-version": {"7.1"}}})
}

func TestListBuilds(t *testing.T) {
	const path = devAPI + "/build/builds"
	const first = `{"count":2,"value":[
	  {"id":9001,"buildNumber":"20261125.1","status":"completed","result":"succeeded","reason":"pullRequest",
	   "sourceBranch":"refs/pull/4711/merge","sourceVersion":"cccccccccccccccccccccccccccccccccccccccc",
	   "queueTime":"2026-11-25T09:40:00.1234567Z","startTime":"2026-11-25T09:40:05Z","finishTime":"2026-11-25T09:50:00Z",
	   "definition":{"id":7,"name":"svc-ci","path":"\\team"},"repository":{"id":"repo-guid-1","type":"TfsGit"},
	   "triggerInfo":{"pr.number":"4711","pr.title":"CONFIDENTIAL title","pr.sourceBranch":"refs/heads/feature/x"},
	   "parameters":"{\"system.pullRequest.pullRequestId\":\"4711\",\"system.pullRequest.sourceBranch\":\"refs/heads/feature/x\",\"system.pullRequest.targetBranch\":\"refs/heads/main\",\"note\":\"CONFIDENTIAL\"}",
	   "requestedFor":{"displayName":"Alice Example"}},
	  {"id":9002,"status":"completed","result":"failed","reason":"individualCI","sourceBranch":"refs/heads/main","sourceVersion":"eeee",
	   "queueTime":"2026-11-25T08:00:00Z","startTime":"2026-11-25T08:00:10Z","finishTime":"2026-11-25T08:07:00Z",
	   "definition":{"id":7,"name":"svc-ci"},"repository":{"id":"repo-guid-1"},
	   "triggerInfo":{"ci.sourceBranch":"refs/heads/main","ci.message":"CONFIDENTIAL commit subject"}}]}`
	const second = `{"count":1,"value":[
	  {"id":9003,"status":"inProgress","reason":"manual","sourceBranch":"refs/heads/main","sourceVersion":"ffff",
	   "queueTime":"2026-11-24T23:00:00Z","startTime":"2026-11-24T23:00:03Z","definition":{"id":3,"name":"nightly"},
	   "repository":{"id":"repo-guid-1"},"triggerInfo":{}}]}`
	handler := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if r.URL.Query().Get("continuationToken") == "" {
			w.Header().Set("x-ms-continuationtoken", "2026-11-25T08:07:00.0000000Z")
			writeJSON(w, first)
			return
		}
		writeJSON(w, second)
	}

	c, rec := newClient(t, devOrg, 2, handler)
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 12, 1, 5, 30, 0, 0, time.FixedZone("IST", 5*3600+1800))
	var pages [][]Build
	err := c.ListBuilds(ctx, BuildQuery{
		DefinitionIDs: []int{3, 7}, RepositoryID: "repo-guid-1",
		ReasonFilter: "pullRequest,individualCI", ResultFilter: "succeeded", StatusFilter: "completed",
		MinTime: &from, MaxTime: &to,
	}, func(page []Build) error {
		pages = append(pages, page)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	at := func(day, hour, minute, sec, nsec int) *time.Time {
		return ptr(time.Date(2026, 11, day, hour, minute, sec, nsec, time.UTC))
	}
	assertEqual(t, "pages", pages, [][]Build{
		{
			{ID: 9001, DefinitionID: 7, DefinitionName: "svc-ci", Reason: "pullRequest", Status: "completed", Result: "succeeded",
				SourceBranch: "refs/pull/4711/merge", SourceVersion: strings.Repeat("c", 40), RepositoryID: "repo-guid-1",
				QueueTime: at(25, 9, 40, 0, 123456700), StartTime: at(25, 9, 40, 5, 0), FinishTime: at(25, 9, 50, 0, 0),
				PRNumber: 4711, PRSourceBranch: "refs/heads/feature/x", PRTargetBranch: "refs/heads/main"},
			{ID: 9002, DefinitionID: 7, DefinitionName: "svc-ci", Reason: "individualCI", Status: "completed", Result: "failed",
				SourceBranch: "refs/heads/main", SourceVersion: "eeee", RepositoryID: "repo-guid-1",
				QueueTime: at(25, 8, 0, 0, 0), StartTime: at(25, 8, 0, 10, 0), FinishTime: at(25, 8, 7, 0, 0)},
		},
		{
			{ID: 9003, DefinitionID: 3, DefinitionName: "nightly", Reason: "manual", Status: "inProgress",
				SourceBranch: "refs/heads/main", SourceVersion: "ffff", RepositoryID: "repo-guid-1",
				QueueTime: at(24, 23, 0, 0, 0), StartTime: at(24, 23, 0, 3, 0)},
		},
	})
	assertNoSecret(t, first, pages)

	want := url.Values{
		"api-version": {"7.1"}, "$top": {"2"}, "queryOrder": {"finishTimeDescending"},
		"definitions": {"3,7"}, "repositoryId": {"repo-guid-1"}, "repositoryType": {"TfsGit"},
		"reasonFilter": {"pullRequest,individualCI"}, "resultFilter": {"succeeded"}, "statusFilter": {"completed"},
		"minTime": {"2026-11-01T00:00:00Z"}, "maxTime": {"2026-12-01T00:00:00Z"},
	}
	next := url.Values{"continuationToken": {"2026-11-25T08:07:00.0000000Z"}}
	for k, v := range want {
		next[k] = v
	}
	assertEqual(t, "queries", queriesOf(rec), []url.Values{want, next})

	c, rec = newClient(t, devOrg, 0, func(w http.ResponseWriter, r *http.Request) { writeJSON(w, `{"count":0,"value":[]}`) })
	if err := c.ListBuilds(ctx, BuildQuery{}, func([]Build) error { t.Error("callback invoked for an empty page"); return nil }); err != nil {
		t.Fatal(err)
	}
	assertEqual(t, "unfiltered query", queriesOf(rec), []url.Values{{"api-version": {"7.1"}, "$top": {"100"}, "queryOrder": {"finishTimeDescending"}}})
}

func TestBuildPullRequestExtraction(t *testing.T) {
	type want struct {
		number         int64
		source, target string
	}
	for name, tc := range map[string]struct {
		json string
		want want
	}{
		"triggerInfo string": {`{"reason":"pullRequest","sourceBranch":"refs/pull/9/merge","triggerInfo":{"pr.number":"123"}}`, want{number: 123}},
		"triggerInfo number": {`{"triggerInfo":{"pr.number":123}}`, want{number: 123}},
		"merge ref only":     {`{"sourceBranch":"refs/pull/456/merge","triggerInfo":{}}`, want{number: 456}},
		"merge ref, no tail": {`{"sourceBranch":"refs/pull/456"}`, want{number: 456}},
		"parameters only": {`{"sourceBranch":"refs/heads/x","parameters":"{\"system.pullRequest.pullRequestId\":\"789\",\"system.pullRequest.sourceBranch\":\"refs/heads/x\",\"system.pullRequest.targetBranch\":\"refs/heads/main\"}"}`,
			want{789, "refs/heads/x", "refs/heads/main"}},
		"parameters as an object": {`{"parameters":{"system.pullRequest.pullRequestId":790,"system.pullRequest.targetBranch":"refs/heads/main"}}`,
			want{number: 790, target: "refs/heads/main"}},
		"CI build":              {`{"reason":"individualCI","sourceBranch":"refs/heads/main","triggerInfo":{"ci.sourceBranch":"refs/heads/main"},"parameters":"{\"system.debug\":\"false\"}"}`, want{}},
		"malformed parameters":  {`{"sourceBranch":"refs/heads/main","parameters":"{not json"}`, want{}},
		"null everything":       {`{"sourceBranch":null,"triggerInfo":null,"parameters":null}`, want{}},
		"non-numeric merge ref": {`{"sourceBranch":"refs/pull/abc/merge","triggerInfo":{"pr.number":""}}`, want{}},
		"lookalike branch":      {`{"sourceBranch":"refs/heads/refs/pull/5/merge"}`, want{}},
	} {
		var w wireBuild
		if err := json.Unmarshal([]byte(tc.json), &w); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		b := w.export()
		assertEqual(t, name, want{b.PRNumber, b.PRSourceBranch, b.PRTargetBranch}, tc.want)
	}
}

func TestListArtifacts(t *testing.T) {
	const body = `{"count":4,"value":[
	  {"id":1,"name":"drop","source":"abc","resource":{"type":"Container","data":"#/24745071/drop",
	    "properties":{"localpath":"/agent/_work/1/a","artifactsize":"123456"},"url":"https://x","downloadUrl":"https://x/dl"}},
	  {"id":2,"name":"coverage","resource":{"type":"PipelineArtifact","data":"F1A2B3C4D5E6",
	    "properties":{"RootId":"F1A2","artifactsize":98765,"HashType":"DEDUP1024K"},"downloadUrl":"https://x/dl2"}},
	  {"id":3,"name":"share","resource":{"type":"FilePath","data":"#/5/not-a-container"}},
	  {"id":4,"name":"odd","resource":{"type":"Container","data":"#/not-a-number/odd","properties":null}}]}`
	c, rec := newClient(t, devOrg, 0, serve(map[string]string{devAPI + "/build/builds/9001/artifacts": body}))
	got, err := c.ListArtifacts(ctx, 9001)
	if err != nil {
		t.Fatal(err)
	}
	assertEqual(t, "artifacts", got, []Artifact{
		{ID: 1, Name: "drop", Type: "Container", ContainerID: 24745071, Size: 123456},
		{ID: 2, Name: "coverage", Type: "PipelineArtifact", Size: 98765},
		{ID: 3, Name: "share", Type: "FilePath"},
		{ID: 4, Name: "odd", Type: "Container"},
	})
	assertEqual(t, "queries", queriesOf(rec), []url.Values{{"api-version": {"7.1"}}})
}

func TestListContainerItems(t *testing.T) {
	const body = `{"count":3,"value":[
	  {"containerId":24745071,"scopeIdentifier":"p1","path":"drop","itemType":"folder","status":"created","dateCreated":"2026-11-25T09:49:00Z"},
	  {"containerId":24745071,"path":"drop/coverage","itemType":"folder"},
	  {"containerId":24745071,"path":"drop/coverage/summary.json","itemType":"file","fileLength":2048,"fileEncoding":1,"contentLocation":"https://x"}]}`
	const path = "/contoso/_apis/resources/Containers/24745071" // organisation-scoped: no project segment
	c, rec := newClient(t, devOrg, 0, serve(map[string]string{path: body}))
	got, err := c.ListContainerItems(ctx, 24745071, "drop")
	if err != nil {
		t.Fatal(err)
	}
	assertEqual(t, "items", got, []ContainerItem{
		{Path: "drop"}, {Path: "drop/coverage"}, {Path: "drop/coverage/summary.json", IsFile: true, Length: 2048},
	})
	if _, err := c.ListContainerItems(ctx, 24745071, ""); err != nil {
		t.Fatal(err)
	}
	calls := rec.all()
	assertEqual(t, "first call", calls[0], call{
		Host: "dev.azure.com", Path: path, RawPath: path, Accept: "application/json",
		Query: url.Values{"itemPath": {"drop"}, "isShallow": {"false"}, "api-version": {"7.1-preview.4"}},
	})
	assertEqual(t, "whole-container query", calls[1].Query, url.Values{"isShallow": {"false"}, "api-version": {"7.1-preview.4"}})
}

func gz(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestGetContainerFile(t *testing.T) {
	payload := []byte(`{"lineRate":0.8125,"note":"` + strings.Repeat("coverage ", 200) + `"}`)
	packed := gz(t, payload)
	files := map[string][]byte{
		"drop/plain.json":   payload,
		"drop/packed.json":  packed, // gzip bytes without any Content-Encoding, as the service sends them
		"drop/bomb.bin":     gz(t, make([]byte, 8<<20)),
		"drop/corrupt.bin":  append([]byte{0x1f, 0x8b}, "definitely not a gzip stream"...),
		"drop/cut-off.json": packed[:len(packed)-12],
		"drop/tiny":         {0x1f},
		"drop/empty":        {},
	}
	const path = "/contoso/_apis/resources/Containers/24745071"
	c, rec := newClient(t, devOrg, 0, func(w http.ResponseWriter, r *http.Request) {
		data, ok := files[r.URL.Query().Get("itemPath")]
		if r.URL.Path != path || !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Write(data)
	})
	if len(packed) >= len(payload) {
		t.Fatal("test setup: payload did not compress")
	}

	for _, tc := range []struct {
		name, item string
		max        int64
		want       []byte
	}{
		{"plain", "drop/plain.json", 1 << 20, payload},
		{"plain at the limit", "drop/plain.json", int64(len(payload)), payload},
		{"gzip is unpacked", "drop/packed.json", 1 << 20, payload},
		{"gzip at the limit", "drop/packed.json", int64(len(payload)), payload},
		{"gzip with the largest limit", "drop/packed.json", math.MaxInt64, payload},
		{"one byte is not gzip", "drop/tiny", 10, []byte{0x1f}},
		{"empty file", "drop/empty", 10, []byte{}},
	} {
		got, err := c.GetContainerFile(ctx, 24745071, tc.item, tc.max)
		if err != nil || !bytes.Equal(got, tc.want) {
			t.Errorf("%s: got %d bytes, %v; want %d bytes", tc.name, len(got), err, len(tc.want))
		}
	}
	assertEqual(t, "first call", rec.all()[0], call{
		Host: "dev.azure.com", Path: path, RawPath: path, Accept: "application/octet-stream",
		Query: url.Values{"itemPath": {"drop/plain.json"}, "api-version": {"7.1-preview.4"}},
	})

	for _, tc := range []struct {
		name, item string
		max        int64
	}{
		{"plain over the limit", "drop/plain.json", int64(len(payload)) - 1},
		{"gzip over the limit once unpacked", "drop/packed.json", int64(len(payload)) - 1},
		{"gzip under the limit only while packed", "drop/packed.json", int64(len(packed))},
		{"decompression bomb", "drop/bomb.bin", 4096},
	} {
		got, err := c.GetContainerFile(ctx, 24745071, tc.item, tc.max)
		if !errors.Is(err, httpx.ErrTooLarge) || got != nil {
			t.Errorf("%s: got %d bytes, %v; want httpx.ErrTooLarge", tc.name, len(got), err)
		}
	}

	for _, item := range []string{"drop/corrupt.bin", "drop/cut-off.json"} {
		got, err := c.GetContainerFile(ctx, 24745071, item, 1<<20)
		if err == nil || got != nil || errors.Is(err, httpx.ErrTooLarge) {
			t.Errorf("%s: got %d bytes, %v; want a decompression error", item, len(got), err)
		}
	}

	if _, err := c.GetContainerFile(ctx, 24745071, "drop/missing", 10); !httpx.IsNotFound(err) {
		t.Errorf("missing file: httpx.IsNotFound(%v) = false", err)
	}

	before := len(rec.all())
	if _, err := c.GetContainerFile(ctx, 24745071, "", 10); err == nil {
		t.Error("empty item path accepted")
	}
	for _, limit := range []int64{0, -1} {
		if _, err := c.GetContainerFile(ctx, 24745071, "drop/plain.json", limit); err == nil {
			t.Errorf("limit %d accepted", limit)
		}
	}
	if after := len(rec.all()); after != before {
		t.Errorf("invalid arguments produced %d requests", after-before)
	}
}

func TestGetTimeline(t *testing.T) {
	const body = `{"records":[
	  {"id":"s1","parentId":null,"type":"Stage","name":"Build","startTime":"2026-11-25T09:40:05.1Z","finishTime":"2026-11-25T09:50:00Z",
	   "state":"completed","result":"succeeded","order":1,"log":null,"task":null},
	  {"id":"j1","parentId":"s1","type":"Job","name":"Job","startTime":"2026-11-25T09:40:06Z","finishTime":"2026-11-25T09:49:59Z",
	   "state":"completed","result":"succeeded","order":1,"log":{"id":5,"type":"Container","url":"https://x"},"task":null},
	  {"id":"t1","parentId":"j1","type":"Task","name":"Run tests","startTime":"2026-11-25T09:41:00Z","finishTime":"2026-11-25T09:45:00Z",
	   "state":"completed","result":"failed","order":3,"log":{"id":9},"task":{"id":"5541a522","name":"DotNetCoreCLI","version":"2.221.0"},
	   "issues":[{"type":"error","message":"CONFIDENTIAL failure text"}]},
	  {"id":"t2","parentId":"j1","type":"Task","name":"Publish","startTime":null,"finishTime":null,"state":"pending","result":null,"order":4,
	   "log":null,"task":{"id":"2ff763a7","name":"PublishBuildArtifacts","version":"1.200.0"}}],
	  "lastChangedBy":"x","lastChangedOn":"2026-11-25T09:50:00Z","id":"tl","changeId":10}`
	const path = devAPI + "/build/builds/9001/timeline"
	c, rec := newClient(t, devOrg, 0, serve(map[string]string{path: body}))
	got, err := c.GetTimeline(ctx, 9001)
	if err != nil {
		t.Fatal(err)
	}
	at := func(hour, minute, sec, nsec int) *time.Time {
		return ptr(time.Date(2026, 11, 25, hour, minute, sec, nsec, time.UTC))
	}
	assertEqual(t, "records", got, []TimelineRecord{
		{ID: "s1", Type: "Stage", Name: "Build", State: "completed", Result: "succeeded", StartTime: at(9, 40, 5, 100000000), FinishTime: at(9, 50, 0, 0)},
		{ID: "j1", ParentID: "s1", Type: "Job", Name: "Job", State: "completed", Result: "succeeded", LogID: 5, StartTime: at(9, 40, 6, 0), FinishTime: at(9, 49, 59, 0)},
		{ID: "t1", ParentID: "j1", Type: "Task", Name: "Run tests", State: "completed", Result: "failed",
			TaskName: "DotNetCoreCLI", TaskVersion: "2.221.0", LogID: 9, StartTime: at(9, 41, 0, 0), FinishTime: at(9, 45, 0, 0)},
		{ID: "t2", ParentID: "j1", Type: "Task", Name: "Publish", State: "pending", TaskName: "PublishBuildArtifacts", TaskVersion: "1.200.0"},
	})
	assertNoSecret(t, body, got)
	assertEqual(t, "calls", rec.all(), []call{{
		Host: "dev.azure.com", Path: path, RawPath: "/contoso/My%20Project/_apis/build/builds/9001/timeline",
		Accept: "application/json", Query: url.Values{"api-version": {"7.1"}},
	}})

	// Purged timelines of very old builds: 204, or 200 with nothing in it.
	for name, h := range map[string]http.HandlerFunc{
		"204":        func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) },
		"empty body": func(w http.ResponseWriter, r *http.Request) { w.Header().Set("Content-Type", "application/json") },
		"blank body": func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, " \n") },
		"no records": func(w http.ResponseWriter, r *http.Request) { writeJSON(w, `{"records":[]}`) },
		"null":       func(w http.ResponseWriter, r *http.Request) { writeJSON(w, `null`) },
	} {
		c, _ := newClient(t, devOrg, 0, h)
		if got, err := c.GetTimeline(ctx, 1); err != nil || got == nil || len(got) != 0 {
			t.Errorf("%s: %#v, %v; want an empty non-nil slice", name, got, err)
		}
	}

	for name, h := range map[string]http.HandlerFunc{
		"sign-in page": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusNonAuthoritativeInfo)
			io.WriteString(w, "<html>Sign in</html>")
		},
		"broken JSON": func(w http.ResponseWriter, r *http.Request) { writeJSON(w, `{"records":[`) },
		"403":         func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) },
	} {
		c, _ := newClient(t, devOrg, 0, h)
		if got, err := c.GetTimeline(ctx, 1); err == nil || got != nil {
			t.Errorf("%s: %v, %v; want an error", name, got, err)
		}
	}
}
