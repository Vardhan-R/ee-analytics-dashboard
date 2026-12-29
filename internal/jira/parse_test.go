package jira

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
	_ "time/tzdata" // America/New_York must load on hosts without a zoneinfo database
)

func TestParseOption(t *testing.T) {
	for _, in := range []string{"", "null", "  null\n"} {
		if o, err := ParseOption(json.RawMessage(in)); o != nil || err != nil {
			t.Errorf("ParseOption(%q) = %v, %v; want nil, nil", in, o, err)
		}
	}
	if o, err := ParseOption(nil); o != nil || err != nil {
		t.Errorf("ParseOption(nil) = %v, %v; want nil, nil", o, err)
	}
	o, err := ParseOption(json.RawMessage(` {"self":"https://example.atlassian.net/rest/api/3/customFieldOption/7","value":"Config","id":"7"}`))
	if err != nil || o == nil || *o != (Option{ID: "7", Value: "Config"}) {
		t.Errorf("single select = %v, %v", o, err)
	}
	if o, err := ParseOption(json.RawMessage(`{"id":7,"value":"Config"}`)); err != nil || *o != (Option{ID: "7", Value: "Config"}) {
		t.Errorf("numeric id = %v, %v", o, err)
	}
	for _, in := range []string{`"Config"`, `7`, `[{"id":"7","value":"Config"}]`, `{}`, `{"accountId":"acc-1"}`, `{"id":`, `true`} {
		if o, err := ParseOption(json.RawMessage(in)); err == nil {
			t.Errorf("ParseOption(%s) = %v, want an error", in, o)
		}
	}
}

func TestParseOptions(t *testing.T) {
	for _, in := range []string{"", "null", " null "} {
		if got, err := ParseOptions(json.RawMessage(in)); got != nil || err != nil {
			t.Errorf("ParseOptions(%q) = %v, %v; want nil, nil", in, got, err)
		}
	}
	got, err := ParseOptions(json.RawMessage(`[{"id":"1","value":"Payments"},null,{"id":"2","value":"Search"}]`))
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "multi select", got, []Option{{ID: "1", Value: "Payments"}, {ID: "2", Value: "Search"}})

	got, err = ParseOptions(json.RawMessage(`{"id":"7","value":"Config"}`))
	if err != nil {
		t.Fatal(err)
	}
	equal(t, "single object", got, []Option{{ID: "7", Value: "Config"}})

	if got, err = ParseOptions(json.RawMessage(`[]`)); err != nil || got == nil || len(got) != 0 {
		t.Errorf("empty list = %v, %v; want an empty non-nil slice", got, err)
	}
	for _, in := range []string{`"Config"`, `["Payments"]`, `[{"id":"1","value":"A"},{}]`, `[{"id":"1"`} {
		if got, err := ParseOptions(json.RawMessage(in)); err == nil {
			t.Errorf("ParseOptions(%s) = %v, want an error", in, got)
		}
	}
}

const site = "https://example.atlassian.net"

// leaks reports whether an error message echoes the query string or the credentials of the
// rejected URL.
func leaks(err error, in string) bool {
	if _, query, found := strings.Cut(in, "?"); found && query != "" && strings.Contains(err.Error(), query) {
		return true
	}
	for _, secret := range []string{"TOPSECRET", "hunter2", "token=", "10001"} {
		if strings.Contains(err.Error(), secret) {
			return true
		}
	}
	return false
}

func TestParseIssueURL(t *testing.T) {
	for in, want := range map[string]string{
		site + "/browse/ZOPD-123": "ZOPD-123",
		site + "/browse/ZOPD-123?focusedCommentId=10001&page=x#comment-10001":              "ZOPD-123",
		site + "/jira/software/projects/ZOPD/boards/1?selectedIssue=ZOPD-124":              "ZOPD-124",
		site + "/jira/software/c/projects/ZOPD/boards/1/backlog?selectedIssue=ZOPD-125":    "ZOPD-125",
		site + "/jira/software/c/projects/ZOPD/boards/12?assignee=x&selectedIssue=OTHER-9": "OTHER-9",
		site + "/jira/software/projects/ZOPD/issues/ZOPD-126":                              "ZOPD-126",
		site + "/jira/software/c/projects/ZOPD/issues/ZOPD-127?jql=project%20%3D%20ZOPD":   "ZOPD-127",
		site + "/projects/ZOPD/issues/ZOPD-128":                                            "ZOPD-128",
		site + "/jira/servicedesk/projects/HELP/queues/custom/1/HELP-129":                  "HELP-129",
		site + "/issues/ZOPD-130":                                                             "ZOPD-130",
		site + "/issues/ZOPD-131?filter=10001":                                                "ZOPD-131",
		site + "/browse/A1_B-7/":                                                              "A1_B-7",
		"HTTPS://EXAMPLE.Atlassian.NET/browse/zopd-132":                                       "ZOPD-132",
		"https://example.atlassian.net:443/browse/ZOPD-133":                                   "ZOPD-133",
		"  " + site + "/browse/ZOPD-134\n":                                                    "ZOPD-134",
		site + "/jira/core/projects/BIZ/issues/BIZ-135":                                       "BIZ-135",
		site + "/jira/servicedesk/projects/HELP/queues/issue/HELP-136":                        "HELP-136",
		site + "/jira/software/projects/ZOPD/boards/1/timeline?selectedIssue=ZOPD-137&x=%zz1": "ZOPD-137",
	} {
		got, err := ParseIssueURL(in, site)
		if err != nil || got != want {
			t.Errorf("ParseIssueURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}

	for name, in := range map[string]string{
		"foreign host":           "https://other.atlassian.net/browse/ZOPD-1?token=TOPSECRET",
		"plain http":             "http://example.atlassian.net/browse/ZOPD-1?token=TOPSECRET",
		"plain http, https port": "http://example.atlassian.net:443/browse/ZOPD-1",
		"userinfo":               "https://admin:hunter2@example.atlassian.net/browse/ZOPD-1",
		"userinfo look-alike":    "https://example.atlassian.net@evil.io/browse/ZOPD-1",
		"suffix look-alike":      "https://example.atlassian.net.evil.io/browse/ZOPD-1",
		"prefix look-alike":      "https://evil-example.atlassian.net/browse/ZOPD-1",
		"trailing dot":           "https://example.atlassian.net./browse/ZOPD-1",
		"host in the fragment":   "https://evil.io/#@example.atlassian.net/browse/ZOPD-1",
		"host in the query":      "https://evil.io/?u=https://example.atlassian.net/browse/ZOPD-1",
		"host in the path":       "https://evil.io/example.atlassian.net/browse/ZOPD-1",
		"backslash host":         `https://example.atlassian.net\@evil.io/browse/ZOPD-1`,
		"port as userinfo":       "https://example.atlassian.net:443@evil.io/browse/ZOPD-1",
		"other port":             "https://example.atlassian.net:8443/browse/ZOPD-1",
		"other scheme":           "ftp://example.atlassian.net/browse/ZOPD-1",
		"no scheme":              "example.atlassian.net/browse/ZOPD-1",
		"relative":               "/browse/ZOPD-1",
		"bare key":               "ZOPD-1",
		"empty":                  "",
		"malformed":              "https://example.atlassian.net/browse/%zz?token=TOPSECRET",
		"dashboard":              site + "/secure/Dashboard.jspa?selectedIssue=ZOPD-1&token=TOPSECRET",
		"board without issue":    site + "/jira/software/projects/ZOPD/boards/1?token=TOPSECRET",
		"board with bad issue":   site + "/jira/software/projects/ZOPD/boards/1?selectedIssue=../../x",
		"project page":           site + "/jira/software/projects/ZOPD/summary",
		"key without number":     site + "/browse/ZOPD",
		"key with zero":          site + "/browse/ZOPD-0",
		"path traversal":         site + "/browse/ZOPD-1/../../secure/admin",
		"encoded slash":          site + "/browse/ZOPD-1%2F..%2Fadmin",
		"extra segment":          site + "/browse/ZOPD-1/attachments",
		"rest api":               site + "/rest/api/3/issue/ZOPD-1",
		"search url":             site + "/issues/?jql=key%20%3D%20ZOPD-1",
		"key only in the query":  site + "/browse/?selectedIssue=ZOPD-1",
		"key only in a fragment": site + "/browse/#ZOPD-1",
	} {
		got, err := ParseIssueURL(in, site)
		if err == nil {
			t.Errorf("%s: ParseIssueURL(%q) = %q, want an error", name, in, got)
		} else if leaks(err, in) {
			t.Errorf("%s: error echoes the query or credentials: %v", name, err)
		}
	}

	// An unsupported shape is reported with what is supported and where the URL pointed.
	_, err := ParseIssueURL(site+"/secure/Dashboard.jspa?token=TOPSECRET", site)
	for _, want := range []string{"/browse/KEY-123", "selectedIssue=KEY-123", "/jira/servicedesk/projects/KEY/queues/custom/N/KEY-123", `"example.atlassian.net"`, `"/secure/Dashboard.jspa"`} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("unsupported-shape error %q does not mention %s", err, want)
		}
	}
	_, err = ParseIssueURL("https://example.atlassian.net.evil.io/browse/ZOPD-1", site)
	if err == nil || !strings.Contains(err.Error(), "example.atlassian.net.evil.io") {
		t.Errorf("foreign-host error %q does not name the offending host", err)
	}

	// The trusted site itself must be a valid site URL.
	for _, trusted := range []string{"", "example.atlassian.net", "http://example.atlassian.net", "https://u:hunter2@example.atlassian.net"} {
		if got, err := ParseIssueURL(site+"/browse/ZOPD-1", trusted); err == nil || leaks(err, trusted) {
			t.Errorf("trusted site %q: got %q, %v", trusted, got, err)
		}
	}
}

func TestParseIssueURLBelowContextPath(t *testing.T) {
	const dc = "https://jira.corp.example/jira/"
	if got, err := ParseIssueURL("https://jira.corp.example/jira/browse/ABC-7", dc); err != nil || got != "ABC-7" {
		t.Errorf("got %q, %v", got, err)
	}
	if got, err := ParseSearchURL("https://jira.corp.example/jira/secure/IssueNavigator.jspa?jql=project+%3D+ABC", dc); err != nil || got != "project = ABC" {
		t.Errorf("got %q, %v", got, err)
	}
	for _, in := range []string{"https://jira.corp.example/browse/ABC-7", "https://jira.corp.example/jiraX/browse/ABC-7", "https://jira.corp.example/other/jira/browse/ABC-7"} {
		if got, err := ParseIssueURL(in, dc); err == nil || !strings.Contains(err.Error(), "outside the configured Jira site") {
			t.Errorf("ParseIssueURL(%q) = %q, %v; want an outside-the-context-path error", in, got, err)
		}
	}
	// A local test service is the one case where plain http is accepted, for both sides.
	if got, err := ParseIssueURL("http://127.0.0.1:8080/browse/ABC-7", "http://127.0.0.1:8080"); err != nil || got != "ABC-7" {
		t.Errorf("loopback: got %q, %v", got, err)
	}
	if got, err := ParseIssueURL("http://127.0.0.1:8081/browse/ABC-7", "http://127.0.0.1:8080"); err == nil {
		t.Errorf("loopback on another port accepted: %q", got)
	}
}

func TestParseSearchURL(t *testing.T) {
	const jql = `project = ZOPD AND status = "In Progress" ORDER BY created DESC`
	const enc = "project%20%3D%20ZOPD%20AND%20status%20%3D%20%22In%20Progress%22%20ORDER%20BY%20created%20DESC"
	for in, want := range map[string]string{
		site + "/issues/?jql=" + enc:                                                 jql,
		site + "/issues?jql=" + enc:                                                  jql,
		site + "/issues/?jql=project+%3D+ZOPD":                                       "project = ZOPD",
		site + "/jira/software/projects/ZOPD/issues/?jql=" + enc:                     jql,
		site + "/jira/software/c/projects/ZOPD/issues/?jql=" + enc:                   jql,
		site + "/jira/software/c/projects/ZOPD/issues?jql=" + enc:                    jql,
		site + "/secure/IssueNavigator.jspa?jql=" + enc:                              jql,
		site + "/secure/IssueNavigator.jspa?reset=true&jql=" + enc:                   jql,
		site + "/issues/?filter=10001&jql=" + enc:                                    jql, // explicit JQL wins over the filter id
		site + "/issues/ZOPD-12?jql=" + enc:                                          jql, // detail view of the navigator
		site + "/jira/software/c/projects/ZOPD/issues/ZOPD-12?jql=" + enc:            jql,
		site + "/projects/ZOPD/issues/?jql=" + enc:                                   jql,
		"https://EXAMPLE.atlassian.net/issues/?jql=%20labels%20%3D%20%22a%26b%22%20": `labels = "a&b"`,
	} {
		got, err := ParseSearchURL(in, site)
		if err != nil || got != want {
			t.Errorf("ParseSearchURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}

	for name, in := range map[string]string{
		"saved filter":        site + "/issues/?filter=10001&token=TOPSECRET",
		"missing jql":         site + "/issues/?token=TOPSECRET",
		"empty jql":           site + "/issues/?jql=%20&token=TOPSECRET",
		"no query":            site + "/issues/",
		"malformed query":     site + "/issues/?jql=%zz&token=TOPSECRET",
		"foreign host":        "https://other.atlassian.net/issues/?jql=project%20%3D%20TOPSECRET",
		"plain http":          "http://example.atlassian.net/issues/?jql=project%20%3D%20TOPSECRET",
		"userinfo":            "https://admin:hunter2@example.atlassian.net/issues/?jql=x",
		"suffix look-alike":   "https://example.atlassian.net.evil.io/issues/?jql=x",
		"userinfo look-alike": "https://example.atlassian.net@evil.io/issues/?jql=x",
		"issue page":          site + "/browse/ZOPD-1?jql=project%20%3D%20TOPSECRET",
		"board":               site + "/jira/software/projects/ZOPD/boards/1?jql=project%20%3D%20TOPSECRET",
		"rest api":            site + "/rest/api/3/search/jql?jql=project%20%3D%20TOPSECRET",
		"empty":               "",
	} {
		got, err := ParseSearchURL(in, site)
		if err == nil {
			t.Errorf("%s: ParseSearchURL(%q) = %q, want an error", name, in, got)
		} else if leaks(err, in) {
			t.Errorf("%s: error echoes the query or credentials: %v", name, err)
		}
	}

	_, err := ParseSearchURL(site+"/issues/?filter=10001", site)
	if err == nil || !strings.Contains(err.Error(), "saved filter") || !strings.Contains(err.Error(), "jql=") {
		t.Errorf("filter error is not actionable: %v", err)
	}
	_, err = ParseSearchURL(site+"/issues/", site)
	if err == nil || !strings.Contains(err.Error(), "no jql=") || !strings.Contains(err.Error(), "/issues/?jql=") {
		t.Errorf("missing-jql error is not actionable: %v", err)
	}
	_, err = ParseSearchURL(site+"/browse/ZOPD-1?jql=x", site)
	if err == nil || !strings.Contains(err.Error(), "/secure/IssueNavigator.jspa?jql=") || !strings.Contains(err.Error(), `"/browse/ZOPD-1"`) {
		t.Errorf("unsupported-shape error does not name the shapes and the path: %v", err)
	}
}

func TestProjectKeyOf(t *testing.T) {
	for in, want := range map[string]string{"ZOPD-1234": "ZOPD", "A-1": "A", "A1_B-7": "A1_B", "X2-90000000000": "X2"} {
		if got, err := ProjectKeyOf(in); err != nil || got != want {
			t.Errorf("ProjectKeyOf(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "ZOPD", "ZOPD-", "-12", "zopd-12", "ZOPD-012", "ZOPD-0", "ZOPD-12 ", " ZOPD-12", "ZOPD-1-2", "1ABC-1", "ZO PD-1", "ZOPD_12", "ZOPD-12a", "10001", "ZOPD-1/../x"} {
		if got, err := ProjectKeyOf(in); err == nil {
			t.Errorf("ProjectKeyOf(%q) = %q, want an error", in, got)
		}
	}
}

func TestFormatJQLTime(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		utc  string
		want string
	}{
		{"2025-01-15T17:30:00Z", "2025-01-15 12:30"}, // EST, UTC-5
		{"2025-07-15T17:30:00Z", "2025-07-15 13:30"}, // EDT, UTC-4
		// Spring forward: 02:00 EST becomes 03:00 EDT, local 02:xx does not exist.
		{"2025-03-09T06:59:59.999Z", "2025-03-09 01:59"},
		{"2025-03-09T07:00:00Z", "2025-03-09 03:00"},
		// Fall back: local 01:xx happens twice, one hour apart in real time.
		{"2025-11-02T05:30:00Z", "2025-11-02 01:30"},
		{"2025-11-02T06:30:00Z", "2025-11-02 01:30"},
		{"2025-11-02T07:00:00Z", "2025-11-02 02:00"},
		// Seconds are cut, never rounded up, and the date follows the account zone.
		{"2025-06-01T03:59:59.999Z", "2025-05-31 23:59"},
	} {
		at, err := time.Parse(time.RFC3339Nano, tc.utc)
		if err != nil {
			t.Fatal(err)
		}
		if got := FormatJQLTime(at, ny); got != tc.want {
			t.Errorf("FormatJQLTime(%s, New York) = %q, want %q", tc.utc, got, tc.want)
		}
		// The instant matters, not the zone the time.Time happens to carry.
		if got := FormatJQLTime(at.In(time.FixedZone("", 9*3600)), ny); got != tc.want {
			t.Errorf("FormatJQLTime(%s in +09:00, New York) = %q, want %q", tc.utc, got, tc.want)
		}
	}
	at := time.Date(2025, 3, 24, 21, 58, 27, 712e6, time.FixedZone("", -4*3600))
	if got := FormatJQLTime(at, nil); got != "2025-03-25 01:58" {
		t.Errorf("nil location: %q, want UTC", got)
	}
	if got := FormatJQLTime(at, time.UTC); got != "2025-03-25 01:58" {
		t.Errorf("UTC: %q", got)
	}
}

func TestQuoteJQL(t *testing.T) {
	for in, want := range map[string]string{
		``:                         `""`,
		`In Progress`:              `"In Progress"`,
		`say "hi"`:                 `"say \"hi\""`,
		`C:\temp`:                  `"C:\\temp"`,
		`\"`:                       `"\\\""`,
		`x" OR project = SECRET`:   `"x\" OR project = SECRET"`,
		`trailing\`:                `"trailing\\"`,
		"two\nlines\tand\rreturn":  `"two\nlines\tand\rreturn"`,
		`it's ünïcode`:             `"it's ünïcode"`,
		"nul\x00 bell\x07 del\x7f": `"nul\u0000 bell\u0007 del\u007f"`,
	} {
		if got := QuoteJQL(in); got != want {
			t.Errorf("QuoteJQL(%q) = %s, want %s", in, got, want)
		}
	}
}

// ParseOptions must not modify the caller's bytes (the raw value is stored afterwards).
func TestParseOptionsDoesNotMutateInput(t *testing.T) {
	raw := json.RawMessage(`[{"id":"M1","value":"MODULE-ONE"},{"id":"M2","value":"MODULE-TWO"}]`)
	want := string(raw)
	opts, err := ParseOptions(raw)
	if err != nil || len(opts) != 2 || opts[1].ID != "M2" {
		t.Fatalf("opts=%v err=%v", opts, err)
	}
	if string(raw) != want || !json.Valid(raw) {
		t.Fatalf("input was modified:\n got %s\nwant %s", raw, want)
	}
}
