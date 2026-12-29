// Package gitx measures line-level change statistics with the native git CLI
// over persistent bare clones.
//
// Azure DevOps REST only reports changed-file counts, so added/removed line
// counts come from `git diff-tree --numstat` run against a local bare
// repository that is kept current with incremental fetches.
//
// Repository content is untrusted. The package therefore never creates a work
// tree, never runs hooks, filters, textconv or external diff drivers, ignores
// system, user and in-tree configuration and attributes, never goes through a
// shell, validates every dynamic value before it becomes an argv element, and
// hands credentials to git only through the environment of a single process
// (GIT_CONFIG_COUNT / GIT_CONFIG_KEY_n / GIT_CONFIG_VALUE_n), never through
// argv or a file.
//
// All revision parameters are full object IDs (40 or 64 lower-case hex
// digits); ref names are only accepted by ResolveRef and as fetch refspecs.
// Clones are SHA-1 repositories, which is what Azure DevOps serves, so a
// 64-digit ID is well formed but never available.
package gitx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ee-analytics/internal/redact"
)

// DiffConfigVersion identifies the diff policy; bump when flags change (stored with every measurement).
const DiffConfigVersion = "git-numstat-v1"

// EmptyTreeSHA is the well-known SHA-1 empty tree used as the base for root commits.
const EmptyTreeSHA = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

var (
	// ErrCommitUnavailable reports a well-formed object ID that is not in the
	// local clone, or is not a commit where one is required.
	ErrCommitUnavailable = errors.New("gitx: commit not available in local clone")
	// ErrInvalidArgument reports input that failed validation; git was not run.
	ErrInvalidArgument = errors.New("gitx: invalid argument")
	// ErrRemoteNotAllowed reports a remote URL outside the permitted set; the
	// URL is never part of the error text.
	ErrRemoteNotAllowed = errors.New("gitx: remote not allowed")
)

const (
	defaultTimeout = 5 * time.Minute
	// A fetch of a large repository over a slow link can take hours, and git cannot resume an interrupted
	// fetch: a fixed short limit would kill the same download again and again. Fetches are therefore stopped
	// when they make no progress for defaultFetchStall, with a generous overall cap.
	defaultFetchTimeout = 6 * time.Hour
	defaultFetchStall   = 10 * time.Minute
	versionTimeout      = 30 * time.Second

	// GIT_CONFIG_COUNT, the only way to pass configuration (and with it the
	// credential header) without argv or a file, exists since git 2.31.
	minGitMajor = 2
	minGitMinor = 31

	maxStderrCapture = 64 << 10 // bytes of stderr kept per invocation
	maxStderrInError = 500      // bytes of (redacted) stderr quoted in an error
	killGrace        = 5 * time.Second
)

// Options configures a Git runner.
type Options struct {
	GitPath string        // default: "git" resolved through PATH
	DataDir string        // parent directory for bare clones; created 0700
	Timeout time.Duration // per git invocation except fetch; default 5m when zero
	// FetchTimeout caps one fetch overall; default Timeout when that is set, else 6h.
	FetchTimeout time.Duration
	// FetchStallTimeout stops a fetch that shows no progress (no progress output from git and no growth of the
	// pack directory) for this long; default 10m, negative disables the check.
	FetchStallTimeout time.Duration
	AllowedHosts      []string // HTTPS hosts that remotes may point at
	AllowLocalPaths   bool     // tests: allow absolute local paths / file:// remotes
	// AuthHeader returns a full header line such as "Authorization: Basic xxxx" for fetches; nil = anonymous.
	AuthHeader func(ctx context.Context) (string, error)
	// PartialCloneFilter, when non-empty (e.g. "blob:limit=10m"), is passed as --filter to fetch. Default "" (full objects).
	PartialCloneFilter string
}

// Git runs the git binary in a locked-down environment. It is safe for
// concurrent use.
type Git struct {
	gitPath      string
	dataDir      string
	version      string
	major, minor int
	timeout      time.Duration
	fetchTimeout time.Duration
	stall        time.Duration
	allowedHosts []string
	allowLocal   bool
	authHeader   func(ctx context.Context) (string, error)
	filter       string

	baseEnv []string // static part of every child environment
	baseCfg []kv     // configuration pinned for every invocation

	locks sync.Map // repository directory -> chan struct{}; serialises writers
}

// kv is one configuration entry delivered through GIT_CONFIG_KEY_n/GIT_CONFIG_VALUE_n.
type kv struct{ key, value string }

var reGitVersion = regexp.MustCompile(`^git version ((\d+)\.(\d+)\S*)`)

// New checks the git binary and its version (>= 2.31, needed for GIT_CONFIG_COUNT) and prepares DataDir.
func New(opts Options) (*Git, error) {
	if opts.DataDir == "" {
		return nil, fmt.Errorf("%w: DataDir is required", ErrInvalidArgument)
	}
	if opts.Timeout < 0 || opts.FetchTimeout < 0 {
		return nil, fmt.Errorf("%w: negative Timeout", ErrInvalidArgument)
	}
	if opts.PartialCloneFilter != "" && !rePartialFilter.MatchString(opts.PartialCloneFilter) {
		return nil, fmt.Errorf("%w: unsupported PartialCloneFilter %s", ErrInvalidArgument, quoteArg(opts.PartialCloneFilter))
	}
	hosts, err := normaliseHosts(opts.AllowedHosts)
	if err != nil {
		return nil, err
	}
	dataDir, err := filepath.Abs(opts.DataDir)
	if err != nil {
		return nil, fmt.Errorf("gitx: resolve DataDir: %w", err)
	}

	name := opts.GitPath
	if name == "" {
		name = "git"
	}
	gitPath, err := exec.LookPath(name)
	if err != nil {
		return nil, fmt.Errorf("gitx: git binary not found: %w", err)
	}
	// cmd.Dir differs per invocation, so the binary must not be relative.
	if gitPath, err = filepath.Abs(gitPath); err != nil {
		return nil, fmt.Errorf("gitx: resolve git binary: %w", err)
	}

	// HOME for git: an empty directory, so no user-level configuration,
	// attributes or credential store can be picked up.
	home := filepath.Join(dataDir, ".home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, fmt.Errorf("gitx: prepare DataDir: %w", err)
	}

	fetchTimeout := opts.FetchTimeout
	if fetchTimeout == 0 {
		fetchTimeout = opts.Timeout
	}
	if fetchTimeout == 0 {
		fetchTimeout = defaultFetchTimeout
	}
	stall := opts.FetchStallTimeout
	switch {
	case stall == 0:
		stall = defaultFetchStall
	case stall < 0:
		stall = 0
	}
	g := &Git{
		gitPath:      gitPath,
		dataDir:      dataDir,
		timeout:      opts.Timeout,
		fetchTimeout: fetchTimeout,
		stall:        stall,
		allowedHosts: hosts,
		allowLocal:   opts.AllowLocalPaths,
		authHeader:   opts.AuthHeader,
		filter:       opts.PartialCloneFilter,
	}
	g.baseEnv = baseEnviron(home)
	g.baseCfg = baseConfig(opts.AllowLocalPaths)

	out, err := g.output(context.Background(), call{op: "version", dir: dataDir, args: []string{"version"}, timeout: versionTimeout})
	if err != nil {
		return nil, err
	}
	m := reGitVersion.FindStringSubmatch(strings.TrimSpace(string(out)))
	if m == nil {
		return nil, fmt.Errorf("gitx: %s does not look like git (unexpected `version` output)", gitPath)
	}
	major, _ := strconv.Atoi(m[2])
	minor, _ := strconv.Atoi(m[3])
	if major < minGitMajor || (major == minGitMajor && minor < minGitMinor) {
		return nil, fmt.Errorf("gitx: git %s is too old, need >= %d.%d", m[1], minGitMajor, minGitMinor)
	}
	g.version, g.major, g.minor = m[1], major, minor
	return g, nil
}

// reftable reports whether new and existing clones keep their refs in a reftable instead of one file per ref.
// With loose ref files, two branch names that differ only in case ("Test" and "test/x") collide on a
// case-insensitive file system (macOS, Windows) and the fetch fails; a reftable has no such limit.
// `git init --ref-format` exists since 2.45 and `git refs migrate` since 2.46.
func (g *Git) reftable() bool { return g.major > 2 || (g.major == 2 && g.minor >= 46) }

// Version returns the version reported by the git binary, e.g. "2.50.1".
func (g *Git) Version() string { return g.version }

// inheritedEnv lists the only variables copied from the parent process besides
// PATH: how to reach the network and which certificate authorities to trust.
var inheritedEnv = []string{
	"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "ALL_PROXY",
	"https_proxy", "http_proxy", "no_proxy", "all_proxy",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "CURL_CA_BUNDLE", "GIT_SSL_CAINFO", "GIT_SSL_CAPATH",
}

func baseEnviron(home string) []string {
	path := os.Getenv("PATH")
	if path == "" {
		path = "/usr/local/bin:/usr/bin:/bin"
	}
	noPrompt := noPromptProgram() // with terminal prompts off, git cannot ask anyone
	env := []string{
		"PATH=" + path,
		"HOME=" + home,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=" + noPrompt,
		"GIT_OPTIONAL_LOCKS=0",
		// refs/replace/* could otherwise substitute arbitrary objects.
		"GIT_NO_REPLACE_OBJECTS=1",
		"LC_ALL=C",
	}
	for _, name := range inheritedEnv {
		if v, ok := os.LookupEnv(name); ok && v != "" {
			env = append(env, name+"="+v)
		}
	}
	return env
}

// noPromptProgram returns a program that fails immediately, used wherever git
// would otherwise ask a human for credentials.
func noPromptProgram() string {
	for _, p := range []string{"/usr/bin/false", "/bin/false"} {
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			return p
		}
	}
	return "false"
}

// baseConfig is pinned for every invocation. Environment configuration has the
// highest precedence, so nothing in a repository's own config can undo it.
func baseConfig(allowLocal bool) []kv {
	fileProtocol := "never"
	if allowLocal {
		fileProtocol = "always"
	}
	return []kv{
		// No code from, or on behalf of, the repository.
		{"core.hooksPath", os.DevNull},
		{"core.fsmonitor", "false"},
		{"core.attributesFile", os.DevNull},
		{"attr.tree", EmptyTreeSHA}, // never read .gitattributes out of a commit
		// Byte-exact paths and ref names.
		{"core.quotepath", "false"},
		{"core.precomposeUnicode", "false"},
		// Transports: HTTPS only (plus local files for tests).
		{"protocol.allow", "never"},
		{"protocol.https.allow", "always"},
		{"protocol.ext.allow", "never"},
		{"protocol.file.allow", fileProtocol},
		{"credential.helper", ""},
		{"http.followRedirects", "false"},
		{"http.sslVerify", "true"},
		{"fetch.recurseSubmodules", "false"},
		{"remote.origin.followRemoteHEAD", "never"},
		// Deterministic output.
		{"diff.renames", "true"},
		{"log.mailmap", "false"},
		{"log.showSignature", "false"}, // would run gpg and interleave its output
		// Nothing runs in the background and unreachable history is kept.
		{"gc.auto", "0"},
		{"maintenance.auto", "false"},
	}
}

// call describes one git invocation.
type call struct {
	op      string        // subcommand, used in error messages
	args    []string      // complete argv after the binary
	dir     string        // working directory
	gitDir  string        // exported as GIT_DIR when set, which disables repository discovery
	cfg     []kv          // configuration in addition to the pinned base
	stdin   string        // data for standard input
	lazy    bool          // allow fetching missing promisor objects (network)
	timeout time.Duration // used when Options.Timeout is zero, or always when fixedTimeout is set
	// fixedTimeout makes timeout apply as given (fetch has its own limit, independent of Options.Timeout).
	fixedTimeout bool
	// stall, when positive, stops the process once it shows no progress for that long: nothing written to
	// stderr (git's progress output) and no change in what probe returns.
	stall time.Duration
	probe func() int64
}

func (g *Git) environ(c call) []string {
	n := len(g.baseCfg) + len(c.cfg)
	env := make([]string, 0, len(g.baseEnv)+3+2*n)
	env = append(env, g.baseEnv...)
	if c.gitDir != "" {
		env = append(env, "GIT_DIR="+c.gitDir)
	}
	if !c.lazy {
		env = append(env, "GIT_NO_LAZY_FETCH=1")
	}
	env = append(env, "GIT_CONFIG_COUNT="+strconv.Itoa(n))
	i := 0
	for _, list := range [][]kv{g.baseCfg, c.cfg} {
		for _, e := range list {
			idx := strconv.Itoa(i)
			env = append(env, "GIT_CONFIG_KEY_"+idx+"="+e.key, "GIT_CONFIG_VALUE_"+idx+"="+e.value)
			i++
		}
	}
	return env
}

// gitError is a failed git invocation. It never carries argv, and stderr is
// redacted before it is stored.
type gitError struct {
	op     string
	code   int    // exit status, -1 when git did not exit by itself
	stderr string // redacted, single line, truncated
	cause  error  // context or exec error; nil for a plain non-zero exit
}

func (e *gitError) Error() string {
	var b strings.Builder
	b.WriteString("gitx: git ")
	b.WriteString(e.op)
	if e.cause != nil {
		b.WriteString(": ")
		b.WriteString(e.cause.Error())
	} else {
		b.WriteString(": exit status ")
		b.WriteString(strconv.Itoa(e.code))
	}
	if e.stderr != "" {
		b.WriteString(": ")
		b.WriteString(e.stderr)
	}
	return b.String()
}

func (e *gitError) Unwrap() error { return e.cause }

// exitStatus returns the exit status when err is a git process that ran to
// completion and failed, and -1 for everything else.
func exitStatus(err error) int {
	var ge *gitError
	if errors.As(err, &ge) && ge.cause == nil {
		return ge.code
	}
	return -1
}

// callbackError marks an error returned by a caller-supplied callback, so that
// it is handed back unchanged instead of being reported as a git failure.
type callbackError struct{ err error }

func (e *callbackError) Error() string { return e.err.Error() }
func (e *callbackError) Unwrap() error { return e.err }

// output runs git and returns its standard output.
func (g *Git) output(ctx context.Context, c call) ([]byte, error) {
	var out []byte
	err := g.stream(ctx, c, func(r io.Reader) error {
		var rerr error
		out, rerr = io.ReadAll(r)
		return rerr
	})
	return out, err
}

// stream runs git and lets consume read its standard output while the process
// is running. When consume fails, git is killed.
func (g *Git) stream(ctx context.Context, c call, consume func(io.Reader) error) error {
	timeout := g.timeout
	if timeout <= 0 || (c.fixedTimeout && c.timeout > 0) {
		timeout = c.timeout
	}
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var stalled context.CancelCauseFunc
	if c.stall > 0 {
		ctx, stalled = context.WithCancelCause(ctx)
		defer stalled(nil)
	}

	cmd := exec.CommandContext(ctx, g.gitPath, c.args...)
	cmd.Dir = c.dir
	cmd.Env = g.environ(c)
	if c.stdin != "" {
		cmd.Stdin = strings.NewReader(c.stdin)
	}
	stderr := &capBuffer{limit: maxStderrCapture}
	cmd.Stderr = stderr
	var progress *progressFilter
	if c.stall > 0 {
		progress = &progressFilter{next: stderr}
		cmd.Stderr = progress
	}
	cmd.WaitDelay = killGrace
	killGroupOnCancel(cmd)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return &gitError{op: c.op, code: -1, cause: err}
	}
	if err := cmd.Start(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
		}
		return &gitError{op: c.op, code: -1, cause: err}
	}

	stopWatch := func() {}
	if c.stall > 0 {
		stop := make(chan struct{})
		watchDone := make(chan struct{})
		go func() {
			defer close(watchDone)
			watchProgress(stop, c.stall, progress, c.probe, func() {
				stalled(fmt.Errorf("%w for %s", ErrStalled, c.stall))
			})
		}()
		stopWatch = func() { close(stop); <-watchDone }
	}

	consumeErr := consume(stdout)
	ctxErr := ctx.Err() // sampled before our own cancel below
	if consumeErr != nil {
		cancel() // the rest of the output is of no use
	} else {
		_, _ = io.Copy(io.Discard, stdout)
	}
	waitErr := cmd.Wait()
	stopWatch()
	if progress != nil {
		progress.flush()
	}

	var cb *callbackError
	if errors.As(consumeErr, &cb) {
		return cb.err
	}
	if consumeErr == nil && waitErr == nil {
		return nil
	}
	if consumeErr == nil && ctxErr == nil {
		ctxErr = ctx.Err()
	}
	msg := stderr.scrubbed()
	var exit *exec.ExitError
	switch {
	case ctxErr != nil:
		if cause := context.Cause(ctx); errors.Is(cause, ErrStalled) {
			ctxErr = cause
		}
		if parent.Err() == nil && errors.Is(ctxErr, context.DeadlineExceeded) {
			ctxErr = fmt.Errorf("timed out after %s: %w", timeout, ctxErr)
		}
		return &gitError{op: c.op, code: -1, stderr: msg, cause: ctxErr}
	case errors.As(waitErr, &exit) && exit.ExitCode() > 0:
		return &gitError{op: c.op, code: exit.ExitCode(), stderr: msg}
	case consumeErr != nil:
		return fmt.Errorf("gitx: git %s: %w", c.op, consumeErr)
	default:
		return &gitError{op: c.op, code: -1, stderr: msg, cause: waitErr}
	}
}

// ErrStalled reports a git process that was stopped because it showed no progress for the stall timeout.
var ErrStalled = errors.New("stopped: no progress")

// progressFilter counts everything git writes to stderr as a sign of life and forwards only real messages:
// progress meters (lines rewritten with a carriage return, and their final ", done." line) are dropped so that
// they cannot crowd the error text out of the capture.
type progressFilter struct {
	next   io.Writer
	writes atomic.Int64
	mu     sync.Mutex
	line   []byte
}

var reProgressLine = regexp.MustCompile(`^(remote: )?(Enumerating|Counting|Compressing|Receiving|Resolving|Total|Finding|Checking|Indexing|Unpacking|Updating|Writing)\b`)

func (p *progressFilter) Write(b []byte) (int, error) {
	p.writes.Add(1)
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range b {
		switch c {
		case '\r':
			p.line = p.line[:0] // a meter redrawing itself
		case '\n':
			p.emit()
		default:
			if len(p.line) < 4096 {
				p.line = append(p.line, c)
			}
		}
	}
	return len(b), nil
}

func (p *progressFilter) emit() {
	if len(p.line) > 0 && !reProgressLine.Match(p.line) {
		_, _ = p.next.Write(append(p.line, '\n'))
	}
	p.line = p.line[:0]
}

func (p *progressFilter) flush() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.emit()
}

// watchProgress calls fire once nothing has happened for stall: no stderr write and no change of probe.
func watchProgress(stop <-chan struct{}, stall time.Duration, p *progressFilter, probe func() int64, fire func()) {
	interval := stall / 20
	interval = max(min(interval, 30*time.Second), 10*time.Millisecond)
	t := time.NewTicker(interval)
	defer t.Stop()
	last := time.Now()
	seen := p.writes.Load()
	size := int64(-1)
	if probe != nil {
		size = probe()
	}
	for {
		select {
		case <-stop:
			return
		case now := <-t.C:
			if n := p.writes.Load(); n != seen {
				seen, last = n, now
			}
			if probe != nil {
				if s := probe(); s != size {
					size, last = s, now
				}
			}
			if now.Sub(last) >= stall {
				fire()
				return
			}
		}
	}
}

// capBuffer keeps the first limit bytes written to it and drops the rest.
type capBuffer struct {
	buf       []byte
	limit     int
	truncated bool
}

func (b *capBuffer) Write(p []byte) (int, error) {
	room := b.limit - len(b.buf)
	if len(p) > room {
		b.truncated = true
		if room > 0 {
			b.buf = append(b.buf, p[:room]...)
		}
		return len(p), nil
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

// scrubbed returns the captured text as a single redacted line of at most
// maxStderrInError bytes. Redaction runs over everything captured before the
// text is cut, so a cut can never leave half a secret behind.
func (b *capBuffer) scrubbed() string {
	s := redact.String(string(b.buf))
	if b.truncated && len(s) <= maxStderrInError {
		// The capture limit itself may have split a secret, which then no
		// longer matches; drop the incomplete last line.
		s = s[:strings.LastIndexByte(s, '\n')+1]
	}
	s = strings.Join(strings.Fields(s), " ")
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return '?'
		}
		return r
	}, s)
	if len(s) > maxStderrInError {
		s = strings.ToValidUTF8(s[:maxStderrInError], "") + "..."
	}
	return s
}

// lock serialises writers (EnsureCloned, Fetch) of one repository directory
// within this process.
func (g *Git) lock(ctx context.Context, dir string) (unlock func(), err error) {
	v, _ := g.locks.LoadOrStore(dir, make(chan struct{}, 1))
	sem := v.(chan struct{})
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("gitx: waiting for repository lock: %w", ctx.Err())
	}
}
