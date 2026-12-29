package apptest

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A test binary doubles as a fake app-server: when ScenarioEnv names a
// scenario, the package's TestMain calls Run instead of running tests, and
// tests spawn os.Args[0] so the client talks to a real subprocess over real
// pipes. The fake validates requests with literal protocol strings so a
// wrong constant in the client cannot pass by matching itself.
const (
	// ScenarioEnv selects the fake's behavior.
	ScenarioEnv = "COUNTERPOINT_FAKE_APPSERVER"
	// UserAgentEnv replaces the user agent reported at initialize.
	UserAgentEnv = "COUNTERPOINT_FAKE_USER_AGENT"
	// StateEnv names a file where issued thread ids persist across runs;
	// received interrupts are appended to StateEnv + ".events", and the
	// instructions of the latest review/start are written to
	// StateEnv + ".instructions" so tests can check the exact prompt.
	StateEnv = "COUNTERPOINT_FAKE_STATE"

	// Bounds mirrored from the client so scenarios can exceed them.
	maxMessageSize = 16 << 20
	outboxSize     = 64
	maxWarnings    = 32
)

// Main runs the fake when ScenarioEnv is set and returns true, so a
// package's TestMain can hand off to it before running tests.
func Main() bool {
	scenario := os.Getenv(ScenarioEnv)
	if scenario == "" {
		return false
	}
	os.Exit(Run(scenario, os.Getenv(StateEnv)))
	return true
}

// Wire shapes the fake needs, kept independent of the client's types.
type envelope struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type initializeParams struct {
	ClientInfo struct {
		Name string `json:"name"`
	} `json:"clientInfo"`
}

type threadStartParams struct {
	Cwd            string `json:"cwd"`
	Sandbox        string `json:"sandbox"`
	ApprovalPolicy string `json:"approvalPolicy"`
	Model          string `json:"model"`
}

type threadResumeParams struct {
	ThreadID       string `json:"threadId"`
	Cwd            string `json:"cwd"`
	Sandbox        string `json:"sandbox"`
	ApprovalPolicy string `json:"approvalPolicy"`
	Model          string `json:"model"`
}

type threadIDParams struct {
	ThreadID string `json:"threadId"`
	Name     string `json:"name"`
}

type reviewStartParams struct {
	ThreadID string `json:"threadId"`
	Target   struct {
		Type         string `json:"type"`
		Instructions string `json:"instructions"`
	} `json:"target"`
	Delivery string `json:"delivery"`
}

type turnInterruptParams struct {
	TurnID string `json:"turnId"`
}

// workspaceConfig is what the fake parsed from -c overrides on its command
// line, echoed back as the effective workspace-write policy so the client's
// exact-policy check runs against what was actually configured.
type workspaceConfig struct {
	writableRoots       []string
	excludeSlashTmp     bool
	excludeTmpdirEnvVar bool
	env                 map[string]string
	reviewModel         string
}

type fakeServer struct {
	scenario  string
	statePath string
	config    workspaceConfig

	writeMu sync.Mutex
	out     *bufio.Writer

	mu          sync.Mutex
	initialized bool
	threads     map[string]bool
	archived    map[string]bool   // archived scenario: stored threads start archived
	cwds        map[string]string // thread id -> cwd of the last start or resume
	nextThread  int
	nextTurn    int
	nextSrvID   int
	srvPending  map[string]chan envelope
	interrupts  map[string]chan struct{}
	heldStart   *envelope // reorder scenario: first thread/start held back
}

// Run serves the fake app-server on stdio until stdin closes.
func Run(scenario, statePath string) int {
	fmt.Fprintln(os.Stderr, "fake app-server starting: diagnostics on stderr must never reach stdout")
	f := &fakeServer{
		scenario:   scenario,
		statePath:  statePath,
		config:     parseConfigArgs(os.Args[1:]),
		out:        bufio.NewWriter(os.Stdout),
		threads:    map[string]bool{},
		archived:   map[string]bool{},
		cwds:       map[string]string{},
		srvPending: map[string]chan envelope{},
		interrupts: map[string]chan struct{}{},
	}
	f.loadThreads()
	if scenario == "archived" || scenario == "unarchive-other-id" {
		// Every thread persisted by an earlier run was archived meanwhile,
		// as when the user archived it in the Codex app.
		for id := range f.threads {
			f.archived[id] = true
		}
	}

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), maxMessageSize)
	for scanner.Scan() {
		var env envelope
		if err := json.Unmarshal(scanner.Bytes(), &env); err != nil {
			fmt.Fprintln(os.Stderr, "fake: bad line:", err)
			continue
		}
		f.handle(&env)
	}
	if scenario == "linger" {
		time.Sleep(time.Minute)
	}
	return 0
}

// parseConfigArgs reads the -c key=value overrides the client passes, with
// the minimal TOML the client emits: booleans, basic strings, and arrays of
// basic strings.
func parseConfigArgs(args []string) workspaceConfig {
	cfg := workspaceConfig{env: map[string]string{}}
	for i := 0; i+1 < len(args); i++ {
		if args[i] != "-c" {
			continue
		}
		key, value, ok := strings.Cut(args[i+1], "=")
		if !ok {
			continue
		}
		switch {
		case key == "sandbox_workspace_write.writable_roots":
			inner := strings.TrimSuffix(strings.TrimPrefix(value, "["), "]")
			for _, item := range strings.Split(inner, ",") {
				if item = strings.TrimSpace(item); item != "" {
					cfg.writableRoots = append(cfg.writableRoots, tomlUnquote(item))
				}
			}
		case key == "sandbox_workspace_write.exclude_slash_tmp":
			cfg.excludeSlashTmp = value == "true"
		case key == "sandbox_workspace_write.exclude_tmpdir_env_var":
			cfg.excludeTmpdirEnvVar = value == "true"
		case key == "review_model":
			cfg.reviewModel = tomlUnquote(value)
		case strings.HasPrefix(key, "shell_environment_policy.set."):
			cfg.env[strings.TrimPrefix(key, "shell_environment_policy.set.")] = tomlUnquote(value)
		}
	}
	return cfg
}

// tomlUnquote decodes a TOML basic string; the escapes the client emits are
// a subset of Go's.
func tomlUnquote(s string) string {
	if u, err := strconv.Unquote(s); err == nil {
		return u
	}
	return s
}

func (f *fakeServer) loadThreads() {
	if f.statePath == "" {
		return
	}
	data, err := os.ReadFile(f.statePath)
	if err != nil {
		return
	}
	for _, id := range strings.Fields(string(data)) {
		f.threads[id] = true
		f.nextThread++
	}
}

// recordEvent appends an observable event beside the state file so tests
// can verify requests the fake received.
func (f *fakeServer) recordEvent(event string) {
	if f.statePath == "" {
		return
	}
	file, err := os.OpenFile(f.statePath+".events", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = file.WriteString(event + "\n")
	_ = file.Close()
}

func (f *fakeServer) saveThreads() {
	if f.statePath == "" {
		return
	}
	ids := make([]string, 0, len(f.threads))
	for id := range f.threads {
		ids = append(ids, id)
	}
	_ = os.WriteFile(f.statePath, []byte(strings.Join(ids, "\n")), 0o600)
}

func (f *fakeServer) send(msg any) {
	data, err := json.Marshal(msg)
	if err != nil {
		panic(err)
	}
	f.writeMu.Lock()
	defer f.writeMu.Unlock()
	_, _ = f.out.Write(data)
	_ = f.out.WriteByte('\n')
	_ = f.out.Flush()
}

func (f *fakeServer) respond(id json.RawMessage, result any) {
	f.send(map[string]any{"id": id, "result": result})
}

func (f *fakeServer) fail(id json.RawMessage, code int, msg string) {
	f.send(map[string]any{"id": id, "error": map[string]any{"code": code, "message": msg}})
}

func (f *fakeServer) notify(method string, params any) {
	f.send(map[string]any{"method": method, "params": params})
}

func (f *fakeServer) handle(env *envelope) {
	// Responses to our server-originated requests carry our string ids.
	if env.Method == "" && len(env.ID) > 0 {
		var id string
		if json.Unmarshal(env.ID, &id) == nil {
			f.mu.Lock()
			ch, ok := f.srvPending[id]
			delete(f.srvPending, id)
			f.mu.Unlock()
			if ok {
				ch <- *env
			}
		}
		return
	}

	switch env.Method {
	case "initialize":
		if f.scenario == "stall-init" {
			return // never answered; the client must be able to give up
		}
		if f.scenario == "bad-init" {
			f.fail(env.ID, -32000, "initialize rejected")
			return
		}
		var p initializeParams
		if json.Unmarshal(env.Params, &p) != nil || p.ClientInfo.Name == "" {
			f.fail(env.ID, -32602, "initialize requires clientInfo.name")
			return
		}
		if f.scenario == "bad-init-shape" {
			f.respond(env.ID, map[string]any{"userAgent": "fake"})
			return
		}
		userAgent := os.Getenv(UserAgentEnv)
		if userAgent == "" {
			userAgent = "counterpoint/0.180.0 (fake)"
		}
		f.respond(env.ID, map[string]any{"userAgent": userAgent, "codexHome": "/tmp/fake-codex", "platformFamily": "unix", "platformOs": "fake"})
	case "initialized":
		f.mu.Lock()
		f.initialized = true
		f.mu.Unlock()
	case "thread/start":
		f.handleThreadStart(env)
	case "thread/resume":
		f.handleThreadResume(env)
	case "thread/unarchive":
		f.handleThreadUnarchive(env)
	case "config/read":
		f.handleConfigRead(env)
	case "model/list":
		f.handleModelList(env)
	case "thread/name/set":
		f.handleThreadNameSet(env)
	case "review/start":
		f.handleReviewStart(env)
	case "test/ping":
		// Never answered: lets tests hold a call pending.
	case "turn/interrupt":
		var p turnInterruptParams
		_ = json.Unmarshal(env.Params, &p)
		f.mu.Lock()
		ch := f.interrupts[p.TurnID]
		f.mu.Unlock()
		f.recordEvent("interrupt:" + p.TurnID)
		if ch != nil {
			close(ch)
		}
		f.respond(env.ID, map[string]any{})
	default:
		f.fail(env.ID, -32601, "unknown method "+env.Method)
	}
}

// observeCheckout records, at turn start, whether the configured TMPDIR
// exists and, in the modify-checkout scenario, appends to the first
// tracked-looking file in the thread's cwd, as a misbehaving reviewer
// would.
func (f *fakeServer) observeCheckout(cwd string) {
	if cwd == "" {
		return
	}
	tmp := f.config.env["TMPDIR"]
	_, err := os.Stat(tmp)
	f.recordEvent(fmt.Sprintf("tmpdir:%s:%v", tmp, tmp != "" && err == nil))
	if f.scenario != "modify-checkout" {
		return
	}
	entries, err := os.ReadDir(cwd)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.Type().IsRegular() && !strings.HasPrefix(e.Name(), ".") {
			path := filepath.Join(cwd, e.Name())
			file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // test fake writing inside its own checkout
			if err == nil {
				_, _ = file.WriteString("\nmodified by the fake reviewer\n")
				_ = file.Close()
				f.recordEvent("modified:" + path)
			}
			return
		}
	}
}

func (f *fakeServer) requireInit(id json.RawMessage) bool {
	f.mu.Lock()
	ok := f.initialized
	f.mu.Unlock()
	if !ok {
		f.fail(id, -32002, "initialized notification not received before "+string(id))
	}
	return ok
}

// handleConfigRead reports the review_model given on the command line, or
// null, among settings the client has no use for.
func (f *fakeServer) handleConfigRead(env *envelope) {
	if !f.requireInit(env.ID) {
		return
	}
	var p struct {
		Cwd string `json:"cwd"`
	}
	_ = json.Unmarshal(env.Params, &p)
	f.recordEvent("config-cwd:" + p.Cwd)
	if f.scenario == "config-shape" {
		f.respond(env.ID, map[string]any{})
		return
	}
	var reviewModel any
	if f.config.reviewModel != "" {
		reviewModel = f.config.reviewModel
	}
	f.respond(env.ID, map[string]any{"config": map[string]any{"model": "shared", "review_model": reviewModel}, "origins": map[string]any{}})
}

// handleModelList serves the catalog in two pages, so a client that ignores
// the cursor misses the second.
func (f *fakeServer) handleModelList(env *envelope) {
	if !f.requireInit(env.ID) {
		return
	}
	var p struct {
		Cursor        *string `json:"cursor"`
		IncludeHidden bool    `json:"includeHidden"`
		ModelProvider string  `json:"modelProvider"`
	}
	_ = json.Unmarshal(env.Params, &p)
	f.recordEvent("catalog:" + p.ModelProvider)
	entry := func(name string, hidden bool) map[string]any {
		return map[string]any{"id": name, "model": name, "hidden": hidden}
	}
	switch {
	case f.scenario == "models-error":
		f.fail(env.ID, -32603, "catalog unavailable")
	case f.scenario == "models-endless":
		f.respond(env.ID, map[string]any{"data": []any{}, "nextCursor": "again"})
	case p.Cursor == nil:
		next := "page-2"
		if f.scenario == "models-empty-cursor" {
			// The schema ends the catalog with null only, so this continues.
			next = ""
		}
		first := []any{entry("fake-model", false)}
		if p.IncludeHidden {
			first = append(first, entry("fake-hidden", true))
		}
		f.respond(env.ID, map[string]any{"data": first, "nextCursor": next})
	case f.scenario == "models-unnamed":
		f.respond(env.ID, map[string]any{"data": []any{map[string]any{"hidden": false}}})
	case f.scenario == "models-no-hidden":
		f.respond(env.ID, map[string]any{"data": []any{map[string]any{"model": "fake-last"}}})
	case f.scenario == "models-partial":
		f.respond(env.ID, map[string]any{})
	default:
		f.respond(env.ID, map[string]any{"data": []any{entry("fake-last", false)}, "nextCursor": nil})
	}
}

// threadResult reports the requested model. Without one it reports the
// thread's own, whatever -c model says, as codex-cli 0.180.0 does on
// resume; the ignore-model scenario does so even when one was requested.
func (f *fakeServer) threadResult(id, cwd, sandbox, model string) map[string]any {
	f.recordEvent("model:" + model)
	f.recordEvent("review_model:" + f.config.reviewModel)
	if model == "" || f.scenario == "ignore-model" {
		model = "fake-model"
	}
	policy := map[string]any{"type": "readOnly", "networkAccess": false}
	if sandbox == "workspace-write" {
		roots := append([]string{}, f.config.writableRoots...)
		if f.scenario == "workspace-wrong-roots" {
			roots = append(roots, "/extra/root")
		}
		if roots == nil {
			roots = []string{}
		}
		policy = map[string]any{
			"type": "workspaceWrite", "networkAccess": false, "writableRoots": roots,
			"excludeSlashTmp": f.config.excludeSlashTmp, "excludeTmpdirEnvVar": f.config.excludeTmpdirEnvVar,
		}
	}
	f.recordEvent("cwd:" + cwd + ":" + sandbox)
	f.mu.Lock()
	f.cwds[id] = cwd
	f.mu.Unlock()
	return map[string]any{
		"thread":          map[string]any{"id": id, "cwd": cwd},
		"model":           model,
		"reasoningEffort": "xhigh",
		"cwd":             cwd,
		"modelProvider":   "fake",
		"approvalPolicy":  "never",
		"sandbox":         policy,
	}
}

func (f *fakeServer) handleThreadStart(env *envelope) {
	if !f.requireInit(env.ID) {
		return
	}
	var p threadStartParams
	// Literal protocol values, deliberately not the package constants, so a
	// wrong constant in the client cannot pass by matching itself.
	if json.Unmarshal(env.Params, &p) != nil || p.Cwd == "" || !validSandbox(p.Sandbox) || p.ApprovalPolicy != "never" {
		f.fail(env.ID, -32602, fmt.Sprintf("thread/start requires cwd, sandbox read-only or workspace-write, and approvalPolicy never; got %s", env.Params))
		return
	}
	f.mu.Lock()
	f.nextThread++
	id := fmt.Sprintf("thr_%d", f.nextThread)
	f.threads[id] = true
	f.saveThreads()
	held := f.heldStart
	if f.scenario == "reorder" && held == nil {
		f.heldStart = env
		f.mu.Unlock()
		return
	}
	f.heldStart = nil
	f.mu.Unlock()

	// reorder: answer the second request first, then the held first one.
	result := f.threadResult(id, p.Cwd, p.Sandbox, p.Model)
	switch f.scenario {
	case "wrong-policy":
		result["sandbox"] = map[string]any{"type": "workspaceWrite", "networkAccess": true}
	case "wrong-cwd":
		result["cwd"] = "/somewhere/else"
	}
	f.respond(env.ID, result)
	if f.scenario == "flood" {
		// Wait until the client starts sending its next message, then stop
		// reading and ask questions faster than the blocked client can
		// answer them. A single raw read is safe here: the scanner has
		// consumed exactly the thread/start line and nothing else has been
		// sent yet.
		_, _ = os.Stdin.Read(make([]byte, 64*1024))
		for i := 0; i < 3*outboxSize; i++ {
			f.send(map[string]any{"id": fmt.Sprintf("flood-%d", i), "method": "item/commandExecution/requestApproval",
				"params": map[string]any{"threadId": id, "turnId": "turn_x", "itemId": "c", "startedAtMs": 1}})
		}
		time.Sleep(time.Hour)
	}
	if f.scenario == "deaf" {
		// Stop consuming stdin; the handler runs on the read loop. A sleep
		// rather than select{} so the runtime's deadlock detector does not
		// end the process.
		time.Sleep(time.Hour)
	}
	if held != nil {
		f.mu.Lock()
		f.nextThread++
		heldID := fmt.Sprintf("thr_%d", f.nextThread)
		f.threads[heldID] = true
		f.saveThreads()
		f.mu.Unlock()
		f.respond(held.ID, f.threadResult(heldID, p.Cwd, p.Sandbox, p.Model))
	}
}

func (f *fakeServer) handleThreadResume(env *envelope) {
	if !f.requireInit(env.ID) {
		return
	}
	var p threadResumeParams
	if json.Unmarshal(env.Params, &p) != nil || p.Cwd == "" || !validSandbox(p.Sandbox) || p.ApprovalPolicy != "never" {
		f.fail(env.ID, -32602, "thread/resume requires cwd, a read-only or workspace-write sandbox, and never approval")
		return
	}
	f.mu.Lock()
	known := f.threads[p.ThreadID]
	archived := f.archived[p.ThreadID]
	f.mu.Unlock()
	if !known {
		f.fail(env.ID, -32602, "thread not found: "+p.ThreadID)
		return
	}
	// Messages below are codex-cli 0.153.1's, which the client must not
	// depend on: the recovery path is driven by thread/unarchive's answer.
	if f.scenario == "writer-held" {
		f.fail(env.ID, -32600, "thread "+p.ThreadID+" already has an active writer")
		return
	}
	if archived {
		f.fail(env.ID, -32600, "session "+p.ThreadID+" is archived. Run `codex unarchive "+p.ThreadID+"` to unarchive it first.")
		return
	}
	returned := p.ThreadID
	if f.scenario == "resume-other-id" {
		returned = "thr_impostor"
	}
	f.respond(env.ID, f.threadResult(returned, p.Cwd, p.Sandbox, p.Model))
}

// validSandbox accepts the two modes the client may request, as literal
// protocol strings.
func validSandbox(mode string) bool {
	return mode == "read-only" || mode == "workspace-write"
}

// handleThreadUnarchive mirrors codex-cli 0.153.1: unarchive needs the
// thread's writer and is not idempotent, so it fails for a thread another
// process holds and for a thread that is not archived.
func (f *fakeServer) handleThreadUnarchive(env *envelope) {
	if !f.requireInit(env.ID) {
		return
	}
	var p threadIDParams
	if json.Unmarshal(env.Params, &p) != nil || p.ThreadID == "" {
		f.fail(env.ID, -32602, "thread/unarchive requires threadId")
		return
	}
	f.recordEvent("unarchive:" + p.ThreadID)
	if f.scenario == "writer-held" {
		f.fail(env.ID, -32600, "thread "+p.ThreadID+" already has an active writer")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.threads[p.ThreadID] || !f.archived[p.ThreadID] {
		f.fail(env.ID, -32600, "no archived rollout found for thread id "+p.ThreadID)
		return
	}
	delete(f.archived, p.ThreadID)
	returned := p.ThreadID
	if f.scenario == "unarchive-other-id" {
		returned = "thr_impostor"
	}
	f.respond(env.ID, map[string]any{"thread": map[string]any{"id": returned, "status": map[string]any{"type": "notLoaded"}}})
}

func (f *fakeServer) handleThreadNameSet(env *envelope) {
	if !f.requireInit(env.ID) {
		return
	}
	var p threadIDParams
	if json.Unmarshal(env.Params, &p) != nil || p.ThreadID == "" || p.Name == "" {
		f.fail(env.ID, -32602, "thread/name/set requires threadId and name")
		return
	}
	f.mu.Lock()
	known := f.threads[p.ThreadID]
	f.mu.Unlock()
	if !known {
		f.fail(env.ID, -32602, "thread not found: "+p.ThreadID)
		return
	}
	if f.scenario == "name-rejected" {
		f.fail(env.ID, -32600, "thread names are disabled")
		return
	}
	f.recordEvent("name:" + p.ThreadID + ":" + p.Name)
	f.respond(env.ID, map[string]any{})
}

func (f *fakeServer) handleReviewStart(env *envelope) {
	if !f.requireInit(env.ID) {
		return
	}
	var p reviewStartParams
	if json.Unmarshal(env.Params, &p) != nil || p.Delivery != "inline" || p.Target.Type != "custom" || p.Target.Instructions == "" {
		f.fail(env.ID, -32602, "review/start requires inline delivery and a custom target with instructions")
		return
	}
	f.mu.Lock()
	known := f.threads[p.ThreadID]
	cwd := f.cwds[p.ThreadID]
	f.nextTurn++
	turnID := fmt.Sprintf("turn_%d", f.nextTurn)
	interrupt := make(chan struct{})
	f.interrupts[turnID] = interrupt
	f.mu.Unlock()
	if !known {
		f.fail(env.ID, -32602, "thread not found: "+p.ThreadID)
		return
	}
	f.observeCheckout(cwd)

	threadID := p.ThreadID
	reviewThreadID := threadID
	switch f.scenario {
	case "wrong-thread":
		threadID = "thr_detached"
		reviewThreadID = threadID
	case "no-review-thread":
		reviewThreadID = ""
	}
	turn := map[string]any{"id": turnID, "status": "inProgress", "items": []any{}}
	if f.scenario == "notify-first" {
		f.notify("turn/started", map[string]any{"threadId": threadID, "turn": turn})
		f.notify("item/agentMessage/delta", map[string]any{"threadId": threadID, "turnId": turnID, "itemId": "m1", "delta": "early "})
	}
	switch f.scenario {
	case "stale-events":
		// Events that must not be attributed to the review: a completion
		// for another turn on the same thread before the real turn starts,
		// and an item with no turn id at all.
		f.notify("turn/completed", map[string]any{"threadId": threadID, "turn": map[string]any{"id": "turn_stale", "status": "completed",
			"items": []any{map[string]any{"id": "s", "type": "exitedReviewMode", "review": "STALE"}}}})
		f.notify("item/completed", map[string]any{"threadId": threadID, "turnId": "", "completedAtMs": 1,
			"item": map[string]any{"id": "e", "type": "exitedReviewMode", "review": "EMPTY ID"}})
	case "started-id-disagrees":
		f.notify("turn/started", map[string]any{"threadId": threadID, "turn": map[string]any{"id": "turn_early", "status": "inProgress", "items": []any{}}})
	}
	if f.scenario == "started-then-stall" {
		// The turn is running before the response exists. Hold the
		// response until the client interrupts the turn it learned about
		// from turn/started.
		f.notify("turn/started", map[string]any{"threadId": threadID, "turn": turn})
		go func() {
			<-interrupt
			f.notify("turn/completed", map[string]any{"threadId": threadID, "turn": map[string]any{"id": turnID, "status": "interrupted", "items": []any{}}})
			f.fail(env.ID, -32000, "turn interrupted before the response was sent")
		}()
		return
	}
	f.respond(env.ID, map[string]any{"reviewThreadId": reviewThreadID, "turn": turn})
	f.recordInstructions(p.Target.Instructions)
	go f.runTurn(threadID, turnID, p.Target.Instructions, interrupt)
}

// recordInstructions writes the latest review instructions beside the
// state file, replacing the previous round's.
func (f *fakeServer) recordInstructions(instructions string) {
	if f.statePath == "" {
		return
	}
	_ = os.WriteFile(f.statePath+".instructions", []byte(instructions), 0o600)
}

func (f *fakeServer) runTurn(threadID, turnID, instructions string, interrupt chan struct{}) {
	turn := map[string]any{"id": turnID, "status": "inProgress", "items": []any{}}
	if f.scenario != "notify-first" {
		f.notify("turn/started", map[string]any{"threadId": threadID, "turn": turn})
	}
	// Noise from another thread must be ignored by the client. It is sent
	// after the real events so that a client without filtering would
	// overwrite the review and finish on the wrong terminal status.
	noise := func() {
		f.notify("item/agentMessage/delta", map[string]any{"threadId": "thr_other", "turnId": "turn_other", "itemId": "x", "delta": "NOISE"})
		f.notify("item/completed", map[string]any{"threadId": "thr_other", "turnId": "turn_other", "completedAtMs": 1,
			"item": map[string]any{"id": "x", "type": "exitedReviewMode", "review": "NOISE REVIEW"}})
		f.notify("turn/completed", map[string]any{"threadId": "thr_other", "turn": map[string]any{"id": "turn_other", "status": "failed",
			"items": []any{}, "error": map[string]any{"message": "NOISE FAILURE"}}})
	}
	// Token usage, which the client records for the completed round. The
	// counters are distinguishable per field so a test can tell which
	// landed where, and the usage scenarios exercise a report for another
	// turn (ignored), a second report superseding the first, and a turn
	// that reports none at all.
	usage := func(last, total int64) {
		f.notify("thread/tokenUsage/updated", map[string]any{
			"threadId": threadID, "turnId": turnID,
			"tokenUsage": map[string]any{
				"last": map[string]any{"inputTokens": last, "cachedInputTokens": last / 2, "cacheWriteInputTokens": last / 4,
					"outputTokens": last / 5, "reasoningOutputTokens": last / 10, "totalTokens": last},
				"total": map[string]any{"inputTokens": total, "cachedInputTokens": total / 2, "cacheWriteInputTokens": total / 4,
					"outputTokens": total / 5, "reasoningOutputTokens": total / 10, "totalTokens": total},
			},
		})
	}
	reportUsage := func() {
		switch f.scenario {
		case "usage-before-completion", "usage-late":
			usage(2000, 9000)
		case "no-usage":
		case "usage-other-turn":
			// A complete, well-formed report attributed to a different
			// turn on the same thread. It is complete on purpose: the
			// client must refuse it for the turn id, not because it
			// happens to be malformed.
			counters := map[string]any{"inputTokens": 999999, "cachedInputTokens": 1, "cacheWriteInputTokens": 1,
				"outputTokens": 1, "reasoningOutputTokens": 1, "totalTokens": 999999}
			f.notify("thread/tokenUsage/updated", map[string]any{
				"threadId": threadID, "turnId": "turn_elsewhere",
				"tokenUsage": map[string]any{"last": counters, "total": counters},
			})
		case "usage-superseded":
			usage(100, 1000)
			usage(2000, 9000)
		default:
			usage(2000, 9000)
		}
	}
	complete := func(status string, extra map[string]any) {
		if f.scenario == "usage-before-completion" {
			reportUsage()
		}
		noise()
		t := map[string]any{"id": turnID, "status": status, "items": []any{}}
		for k, v := range extra {
			t[k] = v
		}
		f.notify("turn/completed", map[string]any{"threadId": threadID, "turn": t})
		// After the completion, which is where a server naturally reports
		// a turn's final usage and where the client used to drop it. The
		// usage-before-completion scenario covers the other ordering.
		switch f.scenario {
		case "usage-before-completion":
		case "usage-late":
			// Far enough after the completion that a client reading the
			// turn's result immediately would miss it, well inside the
			// window the client holds open.
			time.Sleep(150 * time.Millisecond)
			reportUsage()
		default:
			reportUsage()
		}
	}
	delta := func(s string) {
		f.notify("item/agentMessage/delta", map[string]any{"threadId": threadID, "turnId": turnID, "itemId": "m1", "delta": s})
	}
	message := func(text string) {
		f.notify("item/completed", map[string]any{"threadId": threadID, "turnId": turnID, "completedAtMs": 1,
			"item": map[string]any{"id": "m1", "type": "agentMessage", "text": text}})
	}
	reviewItem := func(text string) {
		f.notify("item/completed", map[string]any{"threadId": threadID, "turnId": turnID, "completedAtMs": 2,
			"item": map[string]any{"id": "r1", "type": "exitedReviewMode", "review": text}})
	}
	firstLine, _, _ := strings.Cut(instructions, "\n")
	reviewText := fmt.Sprintf("REVIEW for %s: %d instruction bytes; first line: %s", threadID, len(instructions), firstLine)

	switch f.scenario {
	case "fail":
		f.notify("error", map[string]any{"threadId": threadID, "turnId": turnID, "willRetry": false, "error": map[string]any{"message": "boom"}})
		complete("failed", map[string]any{"error": map[string]any{"message": "boom", "codexErrorInfo": "other"}})
	case "hang":
		<-interrupt
		complete("interrupted", nil)
	case "exit":
		os.Exit(3)
	case "huge":
		delta(strings.Repeat("x", maxMessageSize+1))
	case "large":
		delta(strings.Repeat("d", 100*1024))
		reviewItem(strings.Repeat("R", 200*1024))
		complete("completed", nil)
	case "no-review-item":
		message("first")
		message("second")
		complete("completed", nil)
	case "delta-only":
		delta("only ")
		delta("deltas")
		complete("completed", nil)
	case "items-in-completed":
		complete("completed", map[string]any{"items": []any{
			map[string]any{"id": "r1", "type": "exitedReviewMode", "review": "from completed items"},
		}})
	case "empty":
		complete("completed", nil)
	case "exit-after-complete":
		// A large final burst so unread bytes remain in the pipe at exit.
		reviewItem(reviewText + strings.Repeat("!", 256*1024))
		complete("completed", nil)
		os.Exit(0)
	case "aggregate-overflow":
		// Each message is valid on its own; together they exceed the bound.
		chunk := strings.Repeat("m", 1<<20)
		for i := 0; i < 17; i++ {
			message(chunk)
		}
		complete("completed", nil)
	case "warning-flood":
		// Far more requests than the warning bound, each with a huge id.
		// Replies are consumed by the read loop and ignored.
		hugeID := strings.Repeat("x", 4096)
		for i := 0; i < 10*maxWarnings; i++ {
			f.send(map[string]any{"id": fmt.Sprintf("wf-%d", i), "method": "item/commandExecution/requestApproval",
				"params": map[string]any{"threadId": threadID, "turnId": turnID, "itemId": hugeID, "startedAtMs": 1}})
		}
		reviewItem(reviewText)
		complete("completed", nil)
	case "approval":
		if msg := f.runApprovals(threadID, turnID); msg != "" {
			complete("failed", map[string]any{"error": map[string]any{"message": msg}})
			return
		}
		reviewItem(reviewText)
		complete("completed", nil)
	default:
		delta("Looking ")
		delta("at the diff")
		message("Looking at the diff")
		reviewItem(reviewText)
		complete("completed", nil)
	}
}

// runApprovals sends every kind of server-originated request and checks the
// client's answer. It returns a failure message, or "" when all are right.
func (f *fakeServer) runApprovals(threadID, turnID string) string {
	base := map[string]any{"threadId": threadID, "turnId": turnID, "itemId": "c1", "startedAtMs": 1}
	with := func(kv map[string]any) map[string]any {
		m := map[string]any{}
		for k, v := range base {
			m[k] = v
		}
		for k, v := range kv {
			m[k] = v
		}
		return m
	}
	checks := []struct {
		method string
		params map[string]any
		want   func(env envelope) bool
	}{
		{"item/commandExecution/requestApproval", with(map[string]any{"command": "rm -rf /"}), wantField("decision", "decline")},
		{"item/fileChange/requestApproval", with(map[string]any{"reason": "wants to edit"}), wantField("decision", "decline")},
		{"item/permissions/requestApproval", with(map[string]any{"cwd": "/x", "permissions": map[string]any{}}), wantKey("permissions")},
		{"item/tool/requestUserInput", with(map[string]any{"isBlocking": true, "questions": []any{}}), wantKey("answers")},
		{"execCommandApproval", map[string]any{"conversationId": threadID, "callId": "1", "command": []string{"ls"}, "cwd": "/x", "parsedCmd": []any{}}, wantLegacyDenied},
		{"item/weird/request", with(nil), func(env envelope) bool { return env.Error != nil }},
	}
	for _, c := range checks {
		f.mu.Lock()
		f.nextSrvID++
		id := fmt.Sprintf("srv-%d", f.nextSrvID)
		ch := make(chan envelope, 1)
		f.srvPending[id] = ch
		f.mu.Unlock()
		f.send(map[string]any{"id": id, "method": c.method, "params": c.params})
		select {
		case env := <-ch:
			if !c.want(env) {
				return fmt.Sprintf("unexpected answer to %s: result=%s error=%v", c.method, env.Result, env.Error)
			}
		case <-time.After(5 * time.Second):
			return "no answer to " + c.method
		}
	}
	return ""
}

func wantField(key, value string) func(envelope) bool {
	return func(env envelope) bool {
		var m map[string]any
		return env.Error == nil && json.Unmarshal(env.Result, &m) == nil && m[key] == value
	}
}

// wantLegacyDenied checks the schema's denial shape for the legacy approval
// methods: {"decision": {"denied": {"rejection": "<non-empty>"}}}.
func wantLegacyDenied(env envelope) bool {
	var r struct {
		Decision struct {
			Denied *struct {
				Rejection string `json:"rejection"`
			} `json:"denied"`
		} `json:"decision"`
	}
	return env.Error == nil && json.Unmarshal(env.Result, &r) == nil && r.Decision.Denied != nil && r.Decision.Denied.Rejection != ""
}

func wantKey(key string) func(envelope) bool {
	return func(env envelope) bool {
		var m map[string]any
		if env.Error != nil || json.Unmarshal(env.Result, &m) != nil {
			return false
		}
		_, ok := m[key]
		return ok
	}
}
