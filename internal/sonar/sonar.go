// Package sonar is a minimal read-only SonarQube client for analysis history.
package sonar

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"ee-analytics/internal/httpx"
)

// Metric keys requested from SonarQube.
var Metrics = []string{"coverage", "lines_to_cover", "uncovered_lines", "tests", "test_failures", "test_errors", "test_success_density"}

// Analysis is one analysis with the measures recorded at that instant (nil = not reported).
type Analysis struct {
	Key            string
	Date           time.Time
	Revision       string
	Coverage       *float64
	LinesToCover   *int64
	UncoveredLines *int64
	Tests          *int64
	TestFailures   *int64
	TestErrors     *int64
	TestSuccessPct *float64
}

// Client reads one SonarQube server.
type Client struct {
	http *httpx.Client
	base string
}

// AllowedHosts returns the host an httpx.Client must allow for the server.
func AllowedHosts(baseURL string) ([]string, error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Host == "" || u.User != nil {
		return nil, fmt.Errorf("sonar: invalid base URL")
	}
	return []string{strings.ToLower(u.Host)}, nil
}

// New builds a client; the httpx client must already allow the server host.
func New(h *httpx.Client, baseURL string) (*Client, error) {
	if h == nil {
		return nil, errors.New("sonar: http client required")
	}
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if !h.HostAllowed(base + "/api/server/version") {
		return nil, fmt.Errorf("sonar: host of %q is not allowed by the HTTP client", base)
	}
	return &Client{http: h, base: base}, nil
}

func parseTime(s string) (time.Time, error) {
	for _, layout := range []string{"2006-01-02T15:04:05-0700", time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("sonar: unrecognised time %q", s)
}

type paging struct {
	PageIndex int `json:"pageIndex"`
	PageSize  int `json:"pageSize"`
	Total     int `json:"total"`
}

// History returns every analysis of a project branch (ascending by date) joined with its measures.
// branch "" means the project's main branch.
func (c *Client) History(ctx context.Context, projectKey, branch string) ([]Analysis, error) {
	byDate := map[int64]*Analysis{}
	var order []*Analysis
	for page := 1; ; page++ {
		q := url.Values{"project": {projectKey}, "ps": {"500"}, "p": {strconv.Itoa(page)}}
		if branch != "" {
			q.Set("branch", branch)
		}
		var out struct {
			Paging   paging `json:"paging"`
			Analyses []struct {
				Key      string `json:"key"`
				Date     string `json:"date"`
				Revision string `json:"revision"`
			} `json:"analyses"`
		}
		if _, err := c.http.GetJSON(ctx, c.base+"/api/project_analyses/search", q, &out); err != nil {
			return nil, fmt.Errorf("sonar: analyses of %s: %w", projectKey, err)
		}
		for _, a := range out.Analyses {
			t, err := parseTime(a.Date)
			if err != nil {
				return nil, err
			}
			an := &Analysis{Key: a.Key, Date: t, Revision: a.Revision}
			byDate[t.Unix()] = an
			order = append(order, an)
		}
		if len(out.Analyses) == 0 || out.Paging.PageIndex*out.Paging.PageSize >= out.Paging.Total {
			break
		}
	}
	for page := 1; ; page++ {
		q := url.Values{"component": {projectKey}, "metrics": {strings.Join(Metrics, ",")}, "ps": {"1000"}, "p": {strconv.Itoa(page)}}
		if branch != "" {
			q.Set("branch", branch)
		}
		var out struct {
			Paging   paging `json:"paging"`
			Measures []struct {
				Metric  string `json:"metric"`
				History []struct {
					Date  string  `json:"date"`
					Value *string `json:"value"`
				} `json:"history"`
			} `json:"measures"`
		}
		if _, err := c.http.GetJSON(ctx, c.base+"/api/measures/search_history", q, &out); err != nil {
			return nil, fmt.Errorf("sonar: measures of %s: %w", projectKey, err)
		}
		points := 0
		for _, m := range out.Measures {
			for _, h := range m.History {
				points++
				if h.Value == nil {
					continue
				}
				t, err := parseTime(h.Date)
				if err != nil {
					return nil, err
				}
				an := byDate[t.Unix()]
				if an == nil {
					continue // measure without a retained analysis (purged)
				}
				f, ferr := strconv.ParseFloat(*h.Value, 64)
				if ferr != nil {
					continue
				}
				n := int64(f)
				switch m.Metric {
				case "coverage":
					an.Coverage = &f
				case "test_success_density":
					an.TestSuccessPct = &f
				case "lines_to_cover":
					an.LinesToCover = &n
				case "uncovered_lines":
					an.UncoveredLines = &n
				case "tests":
					an.Tests = &n
				case "test_failures":
					an.TestFailures = &n
				case "test_errors":
					an.TestErrors = &n
				}
			}
		}
		if points == 0 || out.Paging.PageIndex*out.Paging.PageSize >= out.Paging.Total {
			break
		}
	}
	out := make([]Analysis, 0, len(order))
	for _, a := range order {
		out = append(out, *a)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Date.Before(out[j].Date) })
	return out, nil
}
