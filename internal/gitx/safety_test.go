package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// plainGit runs the real git in dir the way an unsuspecting user would:
// without any of the hardening the package applies. Used to plant traps and
// to prove that they are armed.
func plainGit(t testing.TB, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(realGit(t), args...)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"LC_ALL=C",
	}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// A repository that tries to get code executed: attributes that select a
// custom diff driver and textconv, drivers that are really configured, and
// hooks. Nothing may run during fetch, log or diff, and the attributes may
// not change what is measured.
func TestUntrustedRepositoryRunsNothing(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	scratch := t.TempDir()
	marker := filepath.Join(scratch, "executed")
	evil := filepath.Join(scratch, "evil.sh")
	script := fmt.Sprintf("#!/bin/sh\necho \"$0 $*\" >> '%s'\nexit 0\n", marker)
	if err := os.WriteFile(evil, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	f := newFixture(t)
	f.write(".gitattributes", strings.Join([]string{
		"* diff=evil filter=evil merge=evil",
		"hidden.txt -diff", // "treat as binary": would hide the lines
		"forced.dat diff",  // "treat as text": would count lines of a binary
		"",
	}, "\n"))
	f.write("code.txt", "1\n2\n")
	f.write("hidden.txt", "1\n2\n3\n")
	f.writeBytes("forced.dat", []byte{0, 1, 2, '\n', 0, '\n'})
	base := f.commit("c1")
	f.write("code.txt", "1\n2\n3\n")
	f.write("hidden.txt", "1\n2\n3\n4\n5\n")
	f.writeBytes("forced.dat", []byte{0, 1, 2, '\n', 0, '\n', 7, '\n'})
	head := f.commit("c2")
	// The remote's own configuration and hooks: never transferred, but armed.
	f.git("config", "diff.evil.command", evil)
	f.git("config", "diff.evil.textconv", evil)
	f.git("config", "filter.evil.clean", evil)
	f.git("config", "filter.evil.smudge", evil)
	f.git("config", "uploadpack.packObjectsHook", evil)
	for _, hook := range []string{"pre-upload-pack", "post-upload-pack", "reference-transaction", "post-checkout", "pre-auto-gc"} {
		f.writeBytes(filepath.Join(".git", "hooks", hook), []byte(script))
		if err := os.Chmod(filepath.Join(f.dir, ".git", "hooks", hook), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	g := newGit(t, nil)
	r := openRepo(t, g)
	if err := r.EnsureCloned(ctx, f.dir); err != nil {
		t.Fatal(err)
	}

	// Worst case for the clone itself: the driver definitions, hooks and an
	// attribute that selects the driver for every path exist locally as
	// well. A plain git honours all of them (see the controls below).
	for _, kv := range [][2]string{
		{"diff.evil.command", evil}, {"diff.evil.textconv", evil},
		{"filter.evil.clean", evil}, {"filter.evil.smudge", evil},
		{"core.fsmonitor", evil}, {"core.hooksPath", filepath.Join(r.Dir(), "hooks")},
	} {
		if out, err := plainGit(t, r.Dir(), "config", kv[0], kv[1]); err != nil {
			t.Fatalf("plant %s: %v\n%s", kv[0], err, out)
		}
	}
	for path, content := range map[string]string{
		"info/attributes":             "* diff=evil filter=evil\n",
		"hooks/reference-transaction": script,
		"hooks/pre-auto-gc":           script,
		"hooks/post-update":           script,
	} {
		full := filepath.Join(r.Dir(), path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if exists(marker) {
		t.Fatalf("setup already ran the trap: %s", marker)
	}

	// Everything the package can do with the repository.
	fetch(t, r)
	fetch(t, r, "+refs/pull/*/merge:refs/remotes/pull/*/merge")
	rootDiff := diffTrees(t, r, "", base)
	st := diffTrees(t, r, base, head)
	commits := logAll(t, r, head)
	getCommit(t, r, head)
	if _, err := r.RemoteBranches(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := resolve(t, r, "refs/heads/main"); !ok {
		t.Fatal("main was not fetched")
	}
	if _, err := r.IsAncestor(ctx, base, head); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.MergeBase(ctx, base, head); err != nil {
		t.Fatal(err)
	}
	if _, err := r.HasCommit(ctx, head); err != nil {
		t.Fatal(err)
	}

	if exists(marker) {
		data, _ := os.ReadFile(marker)
		t.Fatalf("code from the repository was executed:\n%s", data)
	}
	if len(commits) != 2 {
		t.Errorf("%d commits, want 2", len(commits))
	}

	// The .gitattributes of the commit does not decide what is text: if it
	// did, hidden.txt would be reported as binary and forced.dat would have
	// lines.
	wantDiff(t, rootDiff, 3+2+3, 0,
		FileStat{Path: ".gitattributes", ChangeType: "A", Added: 3},
		FileStat{Path: "code.txt", ChangeType: "A", Added: 2},
		FileStat{Path: "forced.dat", ChangeType: "A", Binary: true},
		FileStat{Path: "hidden.txt", ChangeType: "A", Added: 3},
	)
	wantDiff(t, st, 3, 0,
		FileStat{Path: "code.txt", ChangeType: "M", Added: 1},
		FileStat{Path: "forced.dat", ChangeType: "M", Binary: true},
		FileStat{Path: "hidden.txt", ChangeType: "M", Added: 2},
	)

	// The traps were armed: the same clone, driven by a plain git, runs them.
	t.Run("control: hook fires without the hardening", func(t *testing.T) {
		if out, err := plainGit(t, r.Dir(), "update-ref", "refs/control/hook", head); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if !exists(marker) {
			t.Error("the planted hook never fires, so the test above proves nothing about hooks")
		}
		os.Remove(marker)
	})
	t.Run("control: diff driver runs without the hardening", func(t *testing.T) {
		plainGit(t, r.Dir(), "diff-tree", "-r", "-p", "--ext-diff", base, head)
		if !exists(marker) {
			t.Error("the planted diff driver never runs, so the test above proves nothing about drivers")
		}
		os.Remove(marker)
	})
	t.Run("control: textconv runs without the hardening", func(t *testing.T) {
		plainGit(t, r.Dir(), "diff-tree", "-r", "-p", "--textconv", base, head)
		if !exists(marker) {
			t.Error("the planted textconv never runs, so the test above proves nothing about textconv")
		}
		os.Remove(marker)
	})
}

func TestEnsureClonedRejectsRemotes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const password = "s3cr3t-pw-do-not-print"
	local := newFixture(t)

	rejected := []string{
		"https://user:" + password + "@dev.azure.com/org/_git/repo",
		"https://org@dev.azure.com/org/project/_git/repo", // the form ADO hands out
		"https://:" + password + "@dev.azure.com/org/_git/repo",
		"https://evil.example/org/repo",
		"https://dev.azure.com.evil.example/org/repo",
		"https://evil.example/dev.azure.com/repo",
		"https://dev.azure.com:8443/org/repo",
		"https://dev.azure.com@evil.example/org/repo",
		"https://dev.azure.com\\@evil.example/org/repo",
		"https://evil.example\\@dev.azure.com/org/repo",
		"https://evil.example#@dev.azure.com/org/repo",
		"https://evil.example?@dev.azure.com/org/repo",
		"https://dev.azure.com",
		"https://dev.azure.com/",
		"https:///org/repo",
		"https://dev.azure.com/org/repo?access_token=" + password,
		"https://dev.azure.com/org/repo#fragment",
		"https://dev.azure.com/org/re po",
		"https://dev.azure.com/org/repo\n",
		"https://dev.azure.com/org/répo",
		"https://[::1]/org/repo",
		"HTTPS://dev.azure.com/org/repo",
		"http://dev.azure.com/org/repo",
		"ssh://git@dev.azure.com/org/repo",
		"git@ssh.dev.azure.com:v3/org/project/repo",
		"git://dev.azure.com/org/repo",
		"ftp://dev.azure.com/org/repo",
		"ext::sh -c 'touch /tmp/gitx-pwned'",
		"fd::17",
		"file://" + local.dir,
		local.dir,
		"relative/path",
		"./relative",
		"dev.azure.com/org/repo",
		"-u",
		"--upload-pack=touch /tmp/gitx-pwned",
		"",
	}

	rec := newRecorder(t, "")
	g := newGit(t, func(o *Options) {
		o.GitPath = rec.path
		o.AllowLocalPaths = false
		o.AllowedHosts = []string{"dev.azure.com", "Legacy.VisualStudio.com", "git.internal.example:8443"}
	})
	before := len(rec.calls())
	r := openRepo(t, g)
	for _, remote := range rejected {
		err := r.EnsureCloned(ctx, remote)
		if !errors.Is(err, ErrRemoteNotAllowed) {
			t.Errorf("EnsureCloned(%q): err = %v, want ErrRemoteNotAllowed", remote, err)
			continue
		}
		if strings.Contains(err.Error(), password) {
			t.Errorf("EnsureCloned(%q): the error repeats the credential: %v", remote, err)
		}
	}
	if r.Exists() || exists(r.Dir()) {
		t.Error("a rejected remote left a repository behind")
	}
	if n := len(rec.calls()) - before; n != 0 {
		t.Errorf("git ran %d times for rejected remotes", n)
	}

	accepted := []string{
		"https://dev.azure.com/org/project/_git/repo",
		"https://dev.azure.com:443/org/project/_git/repo",
		"https://DEV.Azure.com/org/My%20Project/_git/My%20Repo",
		"https://legacy.visualstudio.com/DefaultCollection/_git/repo",
		"https://git.internal.example:8443/scm/repo.git",
	}
	for _, remote := range accepted {
		if err := r.EnsureCloned(ctx, remote); err != nil {
			t.Errorf("EnsureCloned(%q): %v", remote, err)
			continue
		}
		if got, err := plainGit(t, r.Dir(), "config", "--get", "remote.origin.url"); err != nil || got != remote {
			t.Errorf("origin = %q, %v; want %q", got, err, remote)
		}
	}
	for _, sub := range rec.subcommands()[before:] {
		if sub != "init" && sub != "config" {
			t.Errorf("EnsureCloned ran git %s; only init and config are local", sub)
		}
	}

	t.Run("local remotes need AllowLocalPaths", func(t *testing.T) {
		g := newGit(t, nil) // AllowLocalPaths: true
		r := openRepo(t, g)
		for _, remote := range []string{"relative/path", "./x", "file://relative", "file://host/path", "ssh://git@host/x", "ext::sh -c true", "https://dev.azure.com/org/repo", "git@host:x"} {
			if err := r.EnsureCloned(ctx, remote); !errors.Is(err, ErrRemoteNotAllowed) {
				t.Errorf("EnsureCloned(%q): err = %v, want ErrRemoteNotAllowed", remote, err)
			}
		}
		for _, remote := range []string{local.dir, "file://" + local.dir} {
			if err := r.EnsureCloned(ctx, remote); err != nil {
				t.Errorf("EnsureCloned(%q): %v", remote, err)
			}
			fetch(t, r)
		}
	})

	t.Run("a remote that became disallowed is not fetched", func(t *testing.T) {
		rec := newRecorder(t, `case "$1" in fetch) exit 0;; esac`)
		dataDir := filepath.Join(t.TempDir(), "data")
		open := func(hosts ...string) *Repo {
			g := newGit(t, func(o *Options) {
				o.GitPath, o.DataDir, o.AllowLocalPaths, o.AllowedHosts = rec.path, dataDir, false, hosts
				o.AuthHeader = func(context.Context) (string, error) { return "Authorization: Basic " + password, nil }
			})
			return openRepo(t, g)
		}
		if err := open("old.example").EnsureCloned(ctx, "https://old.example/org/repo"); err != nil {
			t.Fatal(err)
		}
		before := len(rec.calls())
		err := open("new.example").Fetch(ctx)
		if !errors.Is(err, ErrRemoteNotAllowed) {
			t.Fatalf("Fetch: err = %v, want ErrRemoteNotAllowed", err)
		}
		for _, c := range rec.calls()[before:] {
			if c.args[0] == "fetch" {
				t.Error("git fetch ran against a host that is no longer allowed")
			}
			for k, v := range c.env {
				if strings.Contains(v, password) {
					t.Errorf("credential handed to git %s in %s", c.args[0], k)
				}
			}
		}
	})
}

const (
	testToken  = "dG9rZW4tZm9yLWdpdHgtdGVzdHMtMDEyMzQ1Njc4OQ=="
	testHeader = "Authorization: Basic " + testToken
)

// The credential reaches git through the environment of the fetch process and
// through nothing else: not argv, not the environment of other commands, not
// a file.
func TestAuthHeaderTravelsInEnvironmentOnly(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	f.write("f.txt", "1\n")
	base := f.commit("c1")
	f.write("f.txt", "1\n2\n")
	head := f.commit("c2")

	rec := newRecorder(t, "")
	var asked atomic.Int32
	g := newGit(t, func(o *Options) {
		o.GitPath = rec.path
		o.AuthHeader = func(context.Context) (string, error) {
			asked.Add(1)
			return testHeader, nil
		}
	})
	r := cloneOf(t, g, f)
	if n := asked.Load(); n != 1 {
		t.Errorf("AuthHeader was called %d times for one fetch", n)
	}
	wantDiff(t, diffTrees(t, r, base, head), 1, 0, FileStat{Path: "f.txt", ChangeType: "M", Added: 1})
	logAll(t, r, head)
	getCommit(t, r, head)
	if _, err := r.RemoteBranches(ctx); err != nil {
		t.Fatal(err)
	}
	if n := asked.Load(); n != 1 {
		t.Errorf("AuthHeader was called %d times; reading must not need credentials", n)
	}

	fetches := 0
	for _, c := range rec.calls() {
		for _, arg := range c.args {
			if strings.Contains(arg, testToken) {
				t.Errorf("git %s: credential in argv: %q", c.args[0], arg)
			}
			if strings.HasPrefix(arg, "-c") || strings.Contains(strings.ToLower(arg), "extraheader") {
				t.Errorf("git %s: configuration passed in argv: %q", c.args[0], arg)
			}
		}
		if c.args[0] != "fetch" {
			for k, v := range c.env {
				if strings.Contains(v, testToken) {
					t.Errorf("git %s: credential in %s although only fetch needs it", c.args[0], k)
				}
			}
			continue
		}
		fetches++
		if got := c.config()["http.extraHeader"]; got != testHeader {
			t.Errorf("git fetch: http.extraHeader = %q, want the header", got)
		}
	}
	if fetches != 1 {
		t.Errorf("%d fetch invocations recorded, want 1", fetches)
	}

	// Nothing on disk knows the credential.
	config, err := os.ReadFile(filepath.Join(r.Dir(), "config"))
	if err != nil {
		t.Fatal(err)
	}
	if lower := strings.ToLower(string(config)); strings.Contains(lower, "extraheader") || strings.Contains(lower, "authorization") {
		t.Errorf("repository config mentions the header:\n%s", config)
	}
	err = filepath.WalkDir(g.dataDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path)
		if err == nil && bytes.Contains(data, []byte(testToken)) {
			t.Errorf("credential found in %s", path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// For an HTTPS remote the header is bound to the remote's host, so git cannot
// send it anywhere else. The fetch itself is faked: no network in tests.
func TestAuthHeaderIsScopedToRemoteHost(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const remote = "https://dev.azure.com/org/My%20Project/_git/repo"
	rec := newRecorder(t, `case "$1" in fetch) exit 0;; esac`)
	g := newGit(t, func(o *Options) {
		o.GitPath = rec.path
		o.AllowLocalPaths = false
		o.AllowedHosts = []string{"dev.azure.com"}
		o.AuthHeader = func(context.Context) (string, error) { return testHeader + "\n", nil }
	})
	r := openRepo(t, g)
	if err := r.EnsureCloned(ctx, remote); err != nil {
		t.Fatal(err)
	}
	if err := r.Fetch(ctx); err != nil {
		t.Fatal(err)
	}

	calls := rec.calls()
	last := calls[len(calls)-1]
	wantArgs := []string{
		"fetch", "--progress", "--prune", "--no-tags", "--force", // progress feeds the stall check
		"--no-recurse-submodules", "--no-auto-maintenance", "--no-write-fetch-head", "--no-filter",
		"--end-of-options", "origin", "+refs/heads/*:refs/remotes/origin/*",
	}
	if !slices.Equal(last.args, wantArgs) {
		t.Fatalf("fetch argv = %q\nwant         %q", last.args, wantArgs)
	}
	cfg := last.config()
	if got := cfg["http.https://dev.azure.com/.extraHeader"]; got != testHeader {
		t.Errorf("scoped header = %q, want %q; config: %v", got, testHeader, cfg)
	}
	if _, unscoped := cfg["http.extraHeader"]; unscoped {
		t.Error("header is also set for every host")
	}

	// Ask git itself which URLs the header applies to, using exactly the
	// environment the fetch received. `config --get-urlmatch` is local.
	applies := func(url string) string {
		cmd := exec.Command(realGit(t), "config", "--get-urlmatch", "http.extraheader", url)
		cmd.Dir = r.Dir()
		for k, v := range last.env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		out, _ := cmd.Output()
		return strings.TrimSpace(string(out))
	}
	if got := applies(remote + "/info/refs?service=git-upload-pack"); got != testHeader {
		t.Errorf("header does not apply to the remote itself: %q", got)
	}
	for _, other := range []string{
		"https://evil.example/org/repo",
		"https://dev.azure.com.evil.example/org/repo",
		"https://dev.azure.com:8443/org/repo",
		"http://dev.azure.com/org/repo",
	} {
		if got := applies(other); got != "" {
			t.Errorf("header would be sent to %s", other)
		}
	}
}

// git, or the server through git, may echo what it was given. The error that
// leaves the package has the credential masked in every form.
func TestFetchErrorIsRedacted(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	f.write("f.txt", "1\n")
	f.commit("c1")

	// The stand-in fails every fetch and prints the header it was handed:
	// once as a header line, once as the bare token.
	rec := newRecorder(t, `case "$1" in fetch)
	env | sed -n 's/^GIT_CONFIG_VALUE_[0-9]*=\(Authorization: .*\)$/fatal: server rejected "\1"/p' >&2
	env | sed -n 's/^GIT_CONFIG_VALUE_[0-9]*=Authorization: Basic \(.*\)$/remote: token \1 is expired/p' >&2
	exit 128;;
esac`)
	g := newGit(t, func(o *Options) {
		o.GitPath = rec.path
		o.AuthHeader = func(context.Context) (string, error) { return testHeader, nil }
	})
	r := openRepo(t, g)
	if err := r.EnsureCloned(ctx, f.dir); err != nil {
		t.Fatal(err)
	}
	err := r.Fetch(ctx)
	if err == nil {
		t.Fatal("Fetch succeeded although git failed")
	}
	msg := err.Error()
	if strings.Contains(msg, testToken) || strings.Contains(msg, testToken[:12]) {
		t.Errorf("credential in error: %s", msg)
	}
	for _, want := range []string{"git fetch", "exit status 128", "server rejected", "token [REDACTED] is expired"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not mention %q", msg, want)
		}
	}

	t.Run("failing AuthHeader", func(t *testing.T) {
		g := newGit(t, func(o *Options) {
			o.AuthHeader = func(context.Context) (string, error) {
				return "", fmt.Errorf("token endpoint said: Authorization: Bearer %s", testToken)
			}
		})
		r := openRepo(t, g)
		if err := r.EnsureCloned(ctx, f.dir); err != nil {
			t.Fatal(err)
		}
		err := r.Fetch(ctx)
		if err == nil || strings.Contains(err.Error(), testToken) {
			t.Errorf("err = %v; want a failure without the token", err)
		}
	})

	t.Run("malformed header is refused without echo", func(t *testing.T) {
		for _, header := range []string{
			"Basic " + testToken, // no header name
			"Authorization: Basic " + testToken + "\r\nX-Injected: 1", // header injection
			"Bad Name: " + testToken,
			"Authorization:",
		} {
			g := newGit(t, func(o *Options) {
				o.AuthHeader = func(context.Context) (string, error) { return header, nil }
			})
			r := openRepo(t, g)
			if err := r.EnsureCloned(ctx, f.dir); err != nil {
				t.Fatal(err)
			}
			err := r.Fetch(ctx)
			if !errors.Is(err, ErrInvalidArgument) {
				t.Errorf("header %q: err = %v, want ErrInvalidArgument", header, err)
			} else if strings.Contains(err.Error(), testToken) {
				t.Errorf("header %q: error repeats the token: %v", header, err)
			}
		}
	})

	t.Run("empty header means anonymous", func(t *testing.T) {
		g := newGit(t, func(o *Options) {
			o.AuthHeader = func(context.Context) (string, error) { return "", nil }
		})
		cloneOf(t, g, f)
	})
}

// git is started with a minimal environment: nothing of the parent's leaks
// in, except PATH and the network settings.
func TestChildEnvironmentIsMinimal(t *testing.T) {
	// The parent environment a developer or CI might have.
	t.Setenv("GITX_TEST_CANARY", "must-not-leak")
	t.Setenv("GIT_DIR", "/nonexistent/gitx-canary")
	t.Setenv("GIT_WORK_TREE", "/nonexistent/gitx-canary")
	t.Setenv("GIT_SSH_COMMAND", "false")
	t.Setenv("GIT_CONFIG_PARAMETERS", "'core.hooksPath=/nonexistent/gitx-canary'")
	t.Setenv("GIT_ASKPASS", "/nonexistent/gitx-canary")
	t.Setenv("HTTPS_PROXY", "http://proxy.invalid:3128")
	t.Setenv("no_proxy", "localhost,.internal")
	t.Setenv("SSL_CERT_FILE", "/etc/ssl/corporate-ca.pem")

	ctx := t.Context()
	f := newFixture(t)
	f.write("f.txt", "1\n")
	head := f.commit("c1")
	rec := newRecorder(t, "")
	g := newGit(t, func(o *Options) { o.GitPath = rec.path })
	r := cloneOf(t, g, f)
	diffTrees(t, r, "", head)
	logAll(t, r, head)
	if _, err := r.IsAncestor(ctx, head, head); err != nil {
		t.Fatal(err)
	}

	allowed := map[string]bool{
		"PATH": true, "HOME": true, "LC_ALL": true,
		"GIT_CONFIG_NOSYSTEM": true, "GIT_CONFIG_GLOBAL": true, "GIT_ATTR_NOSYSTEM": true,
		"GIT_TERMINAL_PROMPT": true, "GIT_ASKPASS": true,
		"GIT_OPTIONAL_LOCKS": true, "GIT_NO_REPLACE_OBJECTS": true,
		"GIT_DIR": true, "GIT_NO_LAZY_FETCH": true, "GIT_CONFIG_COUNT": true,
		"HTTPS_PROXY": true, "no_proxy": true, "SSL_CERT_FILE": true,
		"PWD": true, "SHLVL": true, "_": true, "OLDPWD": true, // added by the recorder's shell
	}
	home := filepath.Join(g.dataDir, ".home")
	calls := rec.calls()
	if len(calls) < 6 {
		t.Fatalf("only %d invocations recorded", len(calls))
	}
	for _, c := range calls {
		sub := c.args[0]
		for k := range c.env {
			if !allowed[k] && !strings.HasPrefix(k, "GIT_CONFIG_KEY_") && !strings.HasPrefix(k, "GIT_CONFIG_VALUE_") {
				t.Errorf("git %s: unexpected variable %s=%q", sub, k, c.env[k])
			}
		}
		want := map[string]string{
			"HOME":                home,
			"GIT_CONFIG_NOSYSTEM": "1",
			"GIT_CONFIG_GLOBAL":   os.DevNull,
			"GIT_TERMINAL_PROMPT": "0",
			"GIT_OPTIONAL_LOCKS":  "0",
			"LC_ALL":              "C",
			"PATH":                os.Getenv("PATH"),
			"HTTPS_PROXY":         "http://proxy.invalid:3128",
			"no_proxy":            "localhost,.internal",
			"SSL_CERT_FILE":       "/etc/ssl/corporate-ca.pem",
		}
		switch sub {
		case "version", "init":
			if dir, set := c.env["GIT_DIR"]; set {
				t.Errorf("git %s: GIT_DIR=%s leaked from the parent", sub, dir)
			}
		default:
			want["GIT_DIR"] = r.Dir()
		}
		for k, v := range want {
			if c.env[k] != v {
				t.Errorf("git %s: %s=%q, want %q", sub, k, c.env[k], v)
			}
		}
		if askpass := c.env["GIT_ASKPASS"]; filepath.Base(askpass) != "false" {
			t.Errorf("git %s: GIT_ASKPASS=%q can prompt", sub, askpass)
		}
		if lazy := c.env["GIT_NO_LAZY_FETCH"]; (lazy == "1") == (sub == "fetch") {
			t.Errorf("git %s: GIT_NO_LAZY_FETCH=%q", sub, lazy)
		}

		cfg := c.config()
		pinned := map[string]string{
			"core.hooksPath":       os.DevNull,
			"core.fsmonitor":       "false",
			"core.attributesFile":  os.DevNull,
			"attr.tree":            EmptyTreeSHA,
			"core.quotepath":       "false",
			"protocol.allow":       "never",
			"protocol.https.allow": "always",
			"protocol.ext.allow":   "never",
			"protocol.file.allow":  "always", // AllowLocalPaths in this test
			"credential.helper":    "",
			"http.followRedirects": "false",
			"http.sslVerify":       "true",
			"diff.renames":         "true",
			"log.mailmap":          "false",
			"log.showSignature":    "false",
			"gc.auto":              "0",
		}
		for k, v := range pinned {
			if got, ok := cfg[k]; !ok || got != v {
				t.Errorf("git %s: config %s=%q (set: %v), want %q", sub, k, got, ok, v)
			}
		}
		if n := c.env["GIT_CONFIG_COUNT"]; n != fmt.Sprint(len(cfg)) {
			t.Errorf("git %s: GIT_CONFIG_COUNT=%s but %d entries", sub, n, len(cfg))
		}
	}

	// git left nothing in its HOME.
	entries, err := os.ReadDir(home)
	if err != nil || len(entries) != 0 {
		t.Errorf("HOME for git is not empty: %v, %v", entries, err)
	}

	t.Run("file protocol is off without AllowLocalPaths", func(t *testing.T) {
		rec := newRecorder(t, "")
		newGit(t, func(o *Options) { o.GitPath, o.AllowLocalPaths = rec.path, false })
		if got := rec.calls()[0].config()["protocol.file.allow"]; got != "never" {
			t.Errorf("protocol.file.allow=%q, want never", got)
		}
	})
}
