package review

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SnapdragonPartners/counterpoint/internal/appserver"
	"github.com/SnapdragonPartners/counterpoint/internal/gitrepo"
	"github.com/SnapdragonPartners/counterpoint/internal/scratch"
	"github.com/SnapdragonPartners/counterpoint/internal/state"
)

// fakeReviewer records calls and answers from a script.
type fakeReviewer struct {
	mu           sync.Mutex
	started      []string
	resumed      []string
	instructions []string
	closed       int

	resumeErr     error
	reviewErr     error
	blockUntilCtx bool
	// reviewStarted is closed the first time Review is called.
	reviewStarted chan struct{}
	startOnce     sync.Once
	stallSetup    bool // StartThread and ResumeThread block until ctx ends
	omitEffort    bool // ResumeThread reports no reasoning effort, as codex-cli 0.153.1 does
	warnings      []string

	sandboxes   []appserver.Sandbox // one per StartThread or ResumeThread
	currentCwd  string
	extraArgs   [][]string       // per NewReviewer call
	duringSetup func(cwd string) // observes the thread cwd while it exists
	duringTurn  func(cwd string) // runs inside Review, e.g. to modify the checkout

	unarchived     []string
	unarchiveErr   error              // nil: unarchive succeeds and the thread resumes afterwards
	cancelOnResume context.CancelFunc // called before a scripted resume failure is returned
	releaseTurn    chan struct{}      // when set, Review blocks until it is closed or ctx ends
	named          []string
	nameErr        error
	reviewText     string // when set, the review text returned instead of the derived one
	turns          int
	noUsage        bool
	forceUsage     *appserver.Usage

	model            string // reported thread model; "fake" when empty
	catalog          []appserver.Model
	catalogErr       error
	catalogProvider  string // provider the catalog was asked for
	duringCatalog    func()
	editThread       func(*appserver.Thread) // changes what a thread call reports
	codexReviewModel string                  // Codex's own review_model setting
	codexConfigErr   error
	configCwd        string
	stallCatalog     bool          // Models blocks until its context ends
	catalogLeft      time.Duration // time to the deadline when Models was called
}

// report applies a test's changes to a thread response.
func (f *fakeReviewer) report(th appserver.Thread) appserver.Thread {
	if f.editThread != nil {
		f.editThread(&th)
	}
	return th
}

func (f *fakeReviewer) threadModel() string {
	if f.model != "" {
		return f.model
	}
	return "fake"
}

func (f *fakeReviewer) ConfiguredReviewModel(_ context.Context, cwd string) (string, error) {
	f.configCwd = cwd
	return f.codexReviewModel, f.codexConfigErr
}

func (f *fakeReviewer) Models(ctx context.Context, provider string) ([]appserver.Model, error) {
	f.catalogProvider = provider
	if f.duringCatalog != nil {
		f.duringCatalog()
	}
	if deadline, ok := ctx.Deadline(); ok {
		f.catalogLeft = time.Until(deadline)
	}
	if f.stallCatalog {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return f.catalog, f.catalogErr
}

func (f *fakeReviewer) StartThread(ctx context.Context, cwd string, sb appserver.Sandbox) (appserver.Thread, error) {
	if f.stallSetup {
		<-ctx.Done()
		return appserver.Thread{}, ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = append(f.started, cwd)
	f.sandboxes = append(f.sandboxes, sb)
	f.currentCwd = cwd
	if f.duringSetup != nil {
		f.duringSetup(cwd)
	}
	return f.report(appserver.Thread{ID: fmt.Sprintf("thr_%d", len(f.started)), Model: f.threadModel(), Provider: "acme", ReasoningEffort: "xhigh"}), nil
}

func (f *fakeReviewer) ResumeThread(ctx context.Context, id, cwd string, sb appserver.Sandbox) (appserver.Thread, error) {
	if f.stallSetup {
		<-ctx.Done()
		return appserver.Thread{}, ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.resumeErr != nil {
		if f.cancelOnResume != nil {
			// The request ends just as the refusal arrives.
			f.cancelOnResume()
		}
		return appserver.Thread{}, f.resumeErr
	}
	f.resumed = append(f.resumed, id+"@"+cwd)
	f.sandboxes = append(f.sandboxes, sb)
	f.currentCwd = cwd
	if f.duringSetup != nil {
		f.duringSetup(cwd)
	}
	th := f.report(appserver.Thread{ID: id, Model: f.threadModel(), Provider: "acme", ReasoningEffort: "xhigh"})
	if f.omitEffort {
		th.ReasoningEffort = ""
	}
	return th, nil
}

func (f *fakeReviewer) UnarchiveThread(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unarchived = append(f.unarchived, id)
	if f.unarchiveErr != nil {
		return f.unarchiveErr
	}
	f.resumeErr = nil
	return nil
}

func (f *fakeReviewer) SetThreadName(_ context.Context, id, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.named = append(f.named, id+":"+name)
	return f.nameErr
}

func (f *fakeReviewer) AddWarning(w string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.warnings = append(f.warnings, w)
}

func (f *fakeReviewer) Review(ctx context.Context, threadID, instructions string) (*appserver.Review, error) {
	f.startOnce.Do(func() {
		if f.reviewStarted != nil {
			close(f.reviewStarted)
		}
	})
	f.mu.Lock()
	f.instructions = append(f.instructions, instructions)
	block, err, warnings := f.blockUntilCtx, f.reviewErr, f.warnings
	during := f.duringTurn
	gate := f.releaseTurn
	f.mu.Unlock()
	if during != nil {
		during(f.lastCwd())
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, fmt.Errorf("%w: %w", appserver.ErrTurnInterrupted, ctx.Err())
		}
	}
	if block {
		<-ctx.Done()
		return nil, fmt.Errorf("%w: %w", appserver.ErrTurnInterrupted, ctx.Err())
	}
	if err != nil {
		return nil, err
	}
	first, _, _ := strings.Cut(instructions, "\n")
	text := "REVIEW on " + threadID + ": " + first
	if f.reviewText != "" {
		text = f.reviewText
	}
	f.mu.Lock()
	f.turns++
	// Distinct per turn so a test can tell which round's usage was kept.
	u := &appserver.Usage{
		Last:  appserver.UsageBreakdown{Input: int64(100 * f.turns), Total: int64(100 * f.turns)},
		Total: appserver.UsageBreakdown{Input: int64(1000 * f.turns), Total: int64(1000 * f.turns)},
	}
	if f.noUsage {
		u = nil
	}
	if f.forceUsage != nil {
		u = f.forceUsage
	}
	f.mu.Unlock()
	return &appserver.Review{TurnID: "turn_1", Text: text, Warnings: warnings, Usage: u}, nil
}

// lastCwd is the cwd of the most recent StartThread or ResumeThread.
func (f *fakeReviewer) lastCwd() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.currentCwd
}

func (f *fakeReviewer) Close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed++
}

type harness struct {
	repo     *testRepo
	store    *state.Store
	reviewer *fakeReviewer
	spawns   int
	svc      *Service
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	return newHarnessOn(t, filepath.Join(t.TempDir(), "state", "state.json"), filepath.Join(resolvedTempDir(t), "checkouts"))
}

// newHarnessOn builds a harness with its own repository and fake reviewer
// on an existing state file path and checkout root, so two harnesses can
// stand in for two Counterpoint processes sharing one installation.
func newHarnessOn(t *testing.T, statePath, checkoutRoot string) *harness {
	t.Helper()
	h := &harness{repo: newTestRepo(t), reviewer: &fakeReviewer{}}
	h.store = state.NewStore(statePath)
	h.svc = New(Options{
		Store:  h.store,
		Logger: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})),
		NewReviewer: func(_ context.Context, extraArgs []string) (Reviewer, error) {
			h.spawns++
			h.reviewer.mu.Lock()
			h.reviewer.extraArgs = append(h.reviewer.extraArgs, extraArgs)
			h.reviewer.mu.Unlock()
			return h.reviewer, nil
		},
		CheckoutRoot: checkoutRoot,
	})
	return h
}

// key is the harness repository's workflow key for the feature branch.
func (h *harness) key(t *testing.T) string {
	t.Helper()
	repo, err := gitrepo.Open(context.Background(), h.repo.dir)
	if err != nil {
		t.Fatal(err)
	}
	return gitrepo.WorkflowKey(repo.Identity(), "refs/heads/feature")
}

// workflowLockPath is the path of the lock held for a review of the
// harness repository's feature branch.
func (h *harness) workflowLockPath(t *testing.T) string {
	t.Helper()
	return h.store.WorkflowLockPath(h.key(t))
}

// resolvedTempDir is a fresh temp dir with symlinks resolved, so paths the
// service canonicalizes compare equal to it.
func resolvedTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func (h *harness) request(commit, notes string) Request {
	return Request{Repo: h.repo.dir, Branch: "feature", Commit: commit, BranchNotes: notes}
}

func TestFirstRoundStartsThreadAndPersists(t *testing.T) {
	h := newHarness(t)
	tip := h.repo.git("rev-parse", "HEAD")
	res, err := h.svc.Review(context.Background(), h.request(tip[:8], "round one notes"))
	if err != nil {
		t.Fatalf("Review: %v", err)
	}
	if res.Round != 1 || res.Commit != tip || res.Branch != "refs/heads/feature" || res.Repo != h.repo.dir || res.Replayed {
		t.Errorf("result = %+v", res)
	}
	if !strings.Contains(res.Review, "review round 1 of refs/heads/feature") {
		t.Errorf("review text = %q", res.Review)
	}
	if len(h.reviewer.started) != 1 || h.reviewer.started[0] != h.repo.dir || len(h.reviewer.resumed) != 0 {
		t.Errorf("thread calls: started %v resumed %v", h.reviewer.started, h.reviewer.resumed)
	}
	if h.reviewer.closed != 1 {
		t.Errorf("reviewer closed %d times, want 1", h.reviewer.closed)
	}
	if !strings.Contains(h.reviewer.instructions[0], "round one notes") {
		t.Error("branch notes missing from instructions")
	}

	st, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	repo, _ := gitrepo.Open(context.Background(), h.repo.dir)
	wf, ok := st.Get(gitrepo.WorkflowKey(repo.Identity(), "refs/heads/feature"))
	if !ok || wf.ThreadID != "thr_1" || wf.Round != 1 || wf.LastCommit != tip || wf.LastBase != res.Base || wf.LastReview != res.Review {
		t.Errorf("persisted workflow = %+v", wf)
	}
}

func TestIdenticalRequestReplaysWithoutSpawning(t *testing.T) {
	h := newHarness(t)
	tip := h.repo.git("rev-parse", "HEAD")
	first, err := h.svc.Review(context.Background(), h.request(tip, "notes"))
	if err != nil {
		t.Fatal(err)
	}
	again, err := h.svc.Review(context.Background(), h.request(tip[:7], "notes"))
	if err != nil {
		t.Fatal(err)
	}
	if !again.Replayed || again.Review != first.Review || again.Round != 1 {
		t.Errorf("replay = %+v", again)
	}
	if h.spawns != 1 {
		t.Errorf("reviewer spawned %d times, want 1", h.spawns)
	}

	// Changed notes on the same commit is a new round.
	third, err := h.svc.Review(context.Background(), h.request(tip, "revised notes"))
	if err != nil {
		t.Fatal(err)
	}
	if third.Replayed || third.Round != 2 || h.spawns != 2 {
		t.Errorf("revised notes: replayed=%v round=%d spawns=%d", third.Replayed, third.Round, h.spawns)
	}

	// A replay of the second round appends nothing to the review history.
	before := h.workflow(t)
	if len(before.History) != 1 || before.History[0].Round != 1 || before.History[0].Review != first.Review {
		t.Fatalf("history after two rounds = %+v", before.History)
	}
	if again, err := h.svc.Review(context.Background(), h.request(tip, "revised notes")); err != nil || !again.Replayed {
		t.Fatalf("second replay = %+v, %v", again, err)
	}
	if after := h.workflow(t); len(after.History) != 1 || after.Round != 2 || after.LastReview != before.LastReview {
		t.Errorf("replay changed the stored workflow: %+v", after)
	}
}

// workflow loads the stored record for the harness repository's feature
// branch.
func (h *harness) workflow(t *testing.T) state.Workflow {
	t.Helper()
	st, err := state.NewStore(h.store.Path()).Load()
	if err != nil {
		t.Fatal(err)
	}
	repo, err := gitrepo.Open(context.Background(), h.repo.dir)
	if err != nil {
		t.Fatal(err)
	}
	wf, ok := st.Get(gitrepo.WorkflowKey(repo.Identity(), "refs/heads/feature"))
	if !ok {
		t.Fatal("workflow not stored")
	}
	return wf
}

// Each later round quotes the retained verdicts of earlier rounds, oldest
// first, with the previous round taken from the replay copy; once more
// rounds exist than the ledger keeps, the oldest are evicted and disclosed.
func TestLaterRoundsQuoteRetainedVerdictsAndEvictOldest(t *testing.T) {
	h := newHarness(t)
	tip := h.repo.git("rev-parse", "HEAD")
	var results []*Result
	for i := 1; i <= 5; i++ {
		h.reviewer.reviewText = fmt.Sprintf("Verdict of round %d: sentinel-%d.", i, i)
		res, err := h.svc.Review(context.Background(), h.request(tip, fmt.Sprintf("notes %d", i)))
		if err != nil {
			t.Fatalf("round %d: %v", i, err)
		}
		results = append(results, res)
	}
	quote := func(round int) string {
		return fmt.Sprintf("Round %d, commit %s, base %s. The verdict is exactly the text between <<<ROUND %d REVIEW>>> and <<<END ROUND %d REVIEW>>>.\n<<<ROUND %d REVIEW>>>\n%s\n<<<END ROUND %d REVIEW>>>\n",
			round, tip, results[0].Base, round, round, round, results[round-1].Review, round)
	}
	instr := h.reviewer.instructions
	if strings.Contains(instr[0], "Earlier rounds") {
		t.Error("round one quotes history")
	}
	if !strings.Contains(instr[1], quote(1)) || strings.Contains(instr[1], "not retained") {
		t.Errorf("round two prompt:\n%s", instr[1])
	}
	if !strings.Contains(instr[3], quote(1)) || !strings.Contains(instr[3], quote(2)) || !strings.Contains(instr[3], quote(3)) || strings.Contains(instr[3], "not retained") {
		t.Errorf("round four prompt should quote rounds one to three:\n%s", instr[3])
	}
	four := instr[4]
	if strings.Contains(four, "sentinel-1") || !strings.Contains(four, quote(2)) || !strings.Contains(four, quote(3)) || !strings.Contains(four, quote(4)) ||
		!strings.Contains(four, "- Rounds 1 to 1 are not retained; the current branch notes carry the disposition of their findings.\n") {
		t.Errorf("round five prompt should quote rounds two to four and disclose round one:\n%s", four)
	}
	if strings.Index(four, "<<<ROUND 2 REVIEW>>>") > strings.Index(four, "<<<ROUND 3 REVIEW>>>") || strings.Index(four, "<<<ROUND 3 REVIEW>>>") > strings.Index(four, "<<<ROUND 4 REVIEW>>>") {
		t.Error("history is not chronological")
	}

	wf := h.workflow(t)
	if wf.Round != 5 || wf.LastReview != results[4].Review || len(wf.History) != 2 ||
		wf.History[0].Round != 3 || wf.History[0].Review != results[2].Review || wf.History[1].Round != 4 || wf.History[1].Review != results[3].Review ||
		wf.History[0].Commit != tip || wf.History[0].Base != results[0].Base {
		t.Errorf("persisted ledger after five rounds = %+v", wf)
	}
}

// A previous verdict over the per-record bound is quoted as a placeholder
// and persisted as one, never truncated.
func TestOversizedVerdictIsRetainedAsPlaceholder(t *testing.T) {
	h := newHarness(t)
	tip := h.repo.git("rev-parse", "HEAD")
	h.reviewer.reviewText = strings.Repeat("v", state.MaxHistoryRecordBytes+1)
	if _, err := h.svc.Review(context.Background(), h.request(tip, "one")); err != nil {
		t.Fatal(err)
	}
	h.reviewer.reviewText = "short"
	if _, err := h.svc.Review(context.Background(), h.request(tip, "two")); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Review(context.Background(), h.request(tip, "three")); err != nil {
		t.Fatal(err)
	}
	want := "Round 1, commit " + tip + ", base "
	if instr := h.reviewer.instructions[1]; !strings.Contains(instr, want) || !strings.Contains(instr, "exceeded the size limit") || strings.Contains(instr, "vvvv") {
		t.Errorf("round two prompt should name round one as omitted:\n%s", instr)
	}
	if instr := h.reviewer.instructions[2]; !strings.Contains(instr, "exceeded the size limit") || !strings.Contains(instr, "<<<ROUND 2 REVIEW>>>\nshort\n") {
		t.Errorf("round three prompt:\n%s", instr)
	}
	wf := h.workflow(t)
	if len(wf.History) != 2 || wf.History[0].Omitted != state.OmittedTooLarge || wf.History[0].Review != "" || wf.History[1].Review != "short" {
		t.Errorf("persisted history = %+v", wf.History)
	}
}

// fillStateTo adds a filler workflow so the saved state file is exactly
// spare bytes under the size limit. The filler is a complete record.
func rounds(h []state.HistoryRecord) []int {
	out := make([]int, 0, len(h))
	for _, r := range h {
		out = append(out, r.Round)
	}
	return out
}

// stateSpare is how many bytes fillStateTo leaves under the state file
// limit: less than one large history record, so a save that adds one must
// evict.
const stateSpare = 64

func fillStateTo(t *testing.T, store *state.Store) {
	t.Helper()
	spare := stateSpare
	oid := strings.Repeat("f", 40)
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	probe := 1 << 10
	filler := state.Workflow{ThreadID: "thr_filler", LastCommit: oid, LastBase: oid, LastRequestHash: "h", Round: 1, LastReview: strings.Repeat("x", probe)}
	st.Put("filler", filler)
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(store.Path())
	if err != nil {
		t.Fatal(err)
	}
	filler.LastReview = strings.Repeat("x", probe+state.MaxStateFileSize-spare-int(info.Size()))
	st.Put("filler", filler)
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}
	info, _ = os.Stat(store.Path())
	if got := state.MaxStateFileSize - int(info.Size()); got != spare {
		t.Fatalf("state file is %d bytes under the limit, want %d", got, spare)
	}
}

// Under size pressure the review history yields before the completed
// review is lost: first this workflow's, then every workflow's. With no
// history to give up, the save fails as it always has and the previous
// state stays intact.
func TestFullStateFileEvictsHistoryBeforeFailing(t *testing.T) {
	// Records small enough that two of them plus a short newest review
	// stay within the aggregate bound, so nothing is evicted by retention
	// itself and only size pressure can shrink the ledger.
	big := strings.Repeat("r", 20<<10)
	seed := func(t *testing.T) (*harness, string, string) {
		t.Helper()
		h := newHarness(t)
		tip := h.repo.git("rev-parse", "HEAD")
		if _, err := h.svc.Review(context.Background(), h.request(tip, "one")); err != nil {
			t.Fatal(err)
		}
		repo, _ := gitrepo.Open(context.Background(), h.repo.dir)
		return h, tip, gitrepo.WorkflowKey(repo.Identity(), "refs/heads/feature")
	}
	load := func(t *testing.T, h *harness) *state.State {
		t.Helper()
		st, err := h.store.Load()
		if err != nil {
			t.Fatal(err)
		}
		return st
	}

	t.Run("own history", func(t *testing.T) {
		h, tip, key := seed(t)
		st := load(t, h)
		wf, _ := st.Get(key)
		// Two rounds of large verdicts: the next round pushes the replay
		// copy into a 40 KiB ledger, growing the file past the spare.
		wf.Round, wf.LastReview = 2, big
		wf.History = []state.HistoryRecord{{Round: 1, Commit: tip, Base: wf.LastBase, Review: big}}
		st.Put(key, wf)
		if err := h.store.Save(st); err != nil {
			t.Fatal(err)
		}
		fillStateTo(t, h.store)

		h.reviewer.reviewText = "round three verdict"
		res, err := h.svc.Review(context.Background(), h.request(tip, "three"))
		if err != nil {
			t.Fatalf("review should succeed by evicting history: %v", err)
		}
		// Only the oldest record goes: round one is evicted, round two kept.
		after := h.workflow(t)
		if after.Round != 3 || after.LastReview != res.Review || len(after.History) != 1 || after.History[0].Round != 2 || after.History[0].Review != big {
			t.Errorf("stored workflow = %+v, want round 2 retained and round 1 evicted", after)
		}
		if filler, ok := load(t, h).Get("filler"); !ok || filler.Round != 1 || len(filler.LastReview) < 1<<10 {
			t.Errorf("filler workflow damaged: round %d review %d bytes", filler.Round, len(filler.LastReview))
		}
	})

	t.Run("other workflow's history", func(t *testing.T) {
		h, tip, _ := seed(t)
		st := load(t, h)
		oid := strings.Repeat("e", 40)
		other := state.Workflow{ThreadID: "thr_other", LastCommit: oid, LastBase: oid, LastRequestHash: "h", Round: 3, LastReview: "small",
			History: []state.HistoryRecord{{Round: 1, Commit: oid, Base: oid, Review: big}, {Round: 2, Commit: oid, Base: oid, Review: big}}}
		st.Put("other", other)
		if err := h.store.Save(st); err != nil {
			t.Fatal(err)
		}
		fillStateTo(t, h.store)

		// Larger than the spare even after this workflow's own history goes.
		h.reviewer.reviewText = strings.Repeat("t", 4<<10)
		res, err := h.svc.Review(context.Background(), h.request(tip, "two"))
		if err != nil {
			t.Fatalf("review should succeed by evicting the other workflow's history: %v", err)
		}
		// The other workflow's history is the largest, so its oldest record
		// goes first and its newest is kept; this workflow's small history
		// is untouched.
		after := load(t, h)
		if got, _ := after.Get("other"); got.Round != 3 || got.LastReview != "small" || len(got.History) != 1 || got.History[0].Round != 2 || got.ThreadID != "thr_other" {
			t.Errorf("other workflow = %+v, want its replay record intact, round 1 evicted, round 2 kept", got)
		}
		if mine := h.workflow(t); mine.Round != 2 || mine.LastReview != res.Review || len(mine.History) != 1 || mine.History[0].Round != 1 {
			t.Errorf("stored workflow = %+v, want its own single small record kept", mine)
		}
	})

	t.Run("largest history first, newest records kept everywhere", func(t *testing.T) {
		h, tip, _ := seed(t)
		st := load(t, h)
		oid := strings.Repeat("a", 40)
		mid := strings.Repeat("m", 12<<10)
		for _, k := range []string{"w-a", "w-b"} {
			st.Put(k, state.Workflow{ThreadID: "thr_" + k, LastCommit: oid, LastBase: oid, LastRequestHash: "h", Round: 3, LastReview: "s",
				History: []state.HistoryRecord{{Round: 1, Commit: oid, Base: oid, Review: big}, {Round: 2, Commit: oid, Base: oid, Review: mid}}})
		}
		if err := h.store.Save(st); err != nil {
			t.Fatal(err)
		}
		fillStateTo(t, h.store)

		// Needs roughly 40 KiB: both workflows lose their oldest (20 KiB
		// each) before either loses its newest (12 KiB).
		h.reviewer.reviewText = strings.Repeat("v", 36<<10)
		if _, err := h.svc.Review(context.Background(), h.request(tip, "two")); err != nil {
			t.Fatalf("review should succeed by evicting oldest records across workflows: %v", err)
		}
		after := load(t, h)
		for _, k := range []string{"w-a", "w-b"} {
			got, _ := after.Get(k)
			if len(got.History) != 1 || got.History[0].Round != 2 || got.History[0].Review != mid || got.LastReview != "s" {
				t.Errorf("%s = rounds %v, want only round 2 (the newest) retained", k, rounds(got.History))
			}
		}
	})

	t.Run("retries the save when one pass frees too little", func(t *testing.T) {
		h, tip, _ := seed(t)
		// An estimate that always exceeds the overshoot makes each pass
		// evict exactly one record, so the scenario below needs several
		// Save retries rather than one.
		h.svc.recordBytes = func(state.HistoryRecord) int { return 1 << 30 }
		st := load(t, h)
		oid := strings.Repeat("a", 40)
		mid := strings.Repeat("m", 12<<10)
		for _, k := range []string{"w-a", "w-b"} {
			st.Put(k, state.Workflow{ThreadID: "thr_" + k, LastCommit: oid, LastBase: oid, LastRequestHash: "h", Round: 3, LastReview: "s",
				History: []state.HistoryRecord{{Round: 1, Commit: oid, Base: oid, Review: big}, {Round: 2, Commit: oid, Base: oid, Review: mid}}})
		}
		if err := h.store.Save(st); err != nil {
			t.Fatal(err)
		}
		fillStateTo(t, h.store)
		h.reviewer.reviewText = strings.Repeat("v", 36<<10)
		if _, err := h.svc.Review(context.Background(), h.request(tip, "two")); err != nil {
			t.Fatalf("review should succeed after several eviction passes: %v", err)
		}
		after := load(t, h)
		for _, k := range []string{"w-a", "w-b"} {
			if got, _ := after.Get(k); len(got.History) != 1 || got.History[0].Round != 2 {
				t.Errorf("%s = rounds %v, want only round 2 retained", k, rounds(got.History))
			}
		}
	})

	t.Run("no history to evict", func(t *testing.T) {
		h, tip, _ := seed(t)
		fillStateTo(t, h.store)
		before := h.workflow(t)

		h.reviewer.reviewText = strings.Repeat("n", 4<<10)
		_, err := h.svc.Review(context.Background(), h.request(tip, "two"))
		if !errors.Is(err, state.ErrTooLarge) || !strings.Contains(err.Error(), "state was not saved") {
			t.Fatalf("error = %v, want ErrTooLarge after the review completed", err)
		}
		if after := h.workflow(t); after.Round != before.Round || after.LastReview != before.LastReview {
			t.Errorf("failed save changed the stored workflow: %+v", after)
		}
	})
}

func TestSecondRoundResumesThreadAndNamesPreviousTip(t *testing.T) {
	h := newHarness(t)
	first := h.repo.git("rev-parse", "HEAD")
	if _, err := h.svc.Review(context.Background(), h.request(first, "r1")); err != nil {
		t.Fatal(err)
	}
	second := h.repo.commit("feature-2")

	// A fresh service over the same store, as after a restart.
	restarted := New(Options{Store: state.NewStore(h.store.Path()), NewReviewer: func(context.Context, []string) (Reviewer, error) { return h.reviewer, nil }})
	res, err := restarted.Review(context.Background(), h.request(second, "r2"))
	if err != nil {
		t.Fatalf("second round: %v", err)
	}
	if res.Round != 2 || !strings.Contains(res.Review, "on thr_1:") {
		t.Errorf("second round result = %+v", res)
	}
	if len(h.reviewer.resumed) != 1 || !strings.HasPrefix(h.reviewer.resumed[0], "thr_1@") {
		t.Errorf("resumed = %v, want thr_1", h.reviewer.resumed)
	}
	instr := h.reviewer.instructions[1]
	if !strings.Contains(instr, "previously reviewed tip was "+first) || !strings.Contains(instr, "git diff "+first+" "+second) {
		t.Errorf("round two instructions lack the previous tip delta:\n%s", instr)
	}
}

// A resumed round whose thread/resume response omits reasoningEffort must
// still log the configured effort in force, and must label the missing
// value as unreported rather than presenting it as the effort (issue #7).
func TestResumedRoundLogsConfiguredEffortWhenUnreported(t *testing.T) {
	h := newHarness(t)
	first := h.repo.git("rev-parse", "HEAD")
	if _, err := h.svc.Review(context.Background(), h.request(first, "r1")); err != nil {
		t.Fatal(err)
	}
	second := h.repo.commit("feature-2")

	var logs bytes.Buffer
	h.reviewer.omitEffort = true
	restarted := New(Options{
		Store:       state.NewStore(h.store.Path()),
		Logger:      slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})),
		NewReviewer: func(context.Context, []string) (Reviewer, error) { return h.reviewer, nil },
	})
	if _, err := restarted.Review(context.Background(), h.request(second, "r2")); err != nil {
		t.Fatalf("second round: %v", err)
	}
	var starting string
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, `msg="review turn starting"`) && strings.Contains(line, "round=2") {
			starting = line
		}
	}
	if starting == "" {
		t.Fatalf("no round-two start line in logs:\n%s", logs.String())
	}
	if !strings.Contains(starting, "effort="+DefaultReasoningEffort+" ") {
		t.Errorf("configured effort %q missing from: %s", DefaultReasoningEffort, starting)
	}
	if !strings.Contains(starting, `reported_effort="" `) {
		t.Errorf("omitted effort not labelled as unreported in: %s", starting)
	}
}

func TestRewrittenHistoryIsReportedToReviewer(t *testing.T) {
	h := newHarness(t)
	first := h.repo.git("rev-parse", "HEAD")
	if _, err := h.svc.Review(context.Background(), h.request(first, "r1")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.repo.dir, "feature-1.txt"), []byte("amended\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.repo.git("add", "-A")
	h.repo.git("commit", "--quiet", "--amend", "--no-edit")
	amended := h.repo.git("rev-parse", "HEAD")

	if _, err := h.svc.Review(context.Background(), h.request(amended, "r2")); err != nil {
		t.Fatal(err)
	}
	if instr := h.reviewer.instructions[1]; !strings.Contains(instr, "history was rewritten") ||
		!strings.Contains(instr, "History was rewritten since these rounds") || !strings.Contains(instr, "<<<ROUND 1 REVIEW>>>") {
		t.Errorf("rewritten history not reported with the retained verdict:\n%s", instr)
	}
	if wf := h.workflow(t); len(wf.History) != 1 || wf.History[0].Round != 1 || wf.History[0].Commit != first {
		t.Errorf("history not retained across the rewrite: %+v", wf.History)
	}
}

// writerHeld is codex-cli 0.153.1's refusal when another process, such as
// the Codex app with the thread open, holds the thread's writer. Both
// thread/resume and thread/unarchive answer with it.
var writerHeld = &appserver.ServerError{Code: -32600, Message: "thread thr_1 already has an active writer"}

func TestResumeFailureFailsClosed(t *testing.T) {
	h := newHarness(t)
	first := h.repo.git("rev-parse", "HEAD")
	if _, err := h.svc.Review(context.Background(), h.request(first, "r1")); err != nil {
		t.Fatal(err)
	}
	h.reviewer.resumeErr = writerHeld
	h.reviewer.unarchiveErr = writerHeld
	second := h.repo.commit("feature-2")
	_, err := h.svc.Review(context.Background(), h.request(second, "r2"))
	if !errors.Is(err, ErrThreadUnavailable) || !strings.Contains(err.Error(), h.store.Path()) || !strings.Contains(err.Error(), "refs/heads/feature") {
		t.Fatalf("error = %v, want ErrThreadUnavailable naming the workflow and state file", err)
	}
	if !strings.Contains(err.Error(), "archive it there and retry") || strings.Contains(err.Error(), "close") {
		t.Errorf("error = %v, want the archive handoff hint and no advice to close the thread", err)
	}
	if len(h.reviewer.unarchived) != 1 {
		t.Errorf("unarchive attempts = %v, want exactly one", h.reviewer.unarchived)
	}
	if len(h.reviewer.started) != 1 {
		t.Errorf("a replacement thread was started: %v", h.reviewer.started)
	}
	st, _ := h.store.Load()
	repo, _ := gitrepo.Open(context.Background(), h.repo.dir)
	if wf, _ := st.Get(gitrepo.WorkflowKey(repo.Identity(), "refs/heads/feature")); wf.Round != 1 || wf.LastCommit != first {
		t.Errorf("state changed by a failed round: %+v", wf)
	}
}

func TestArchivedThreadIsUnarchivedAndResumed(t *testing.T) {
	h := newHarness(t)
	first := h.repo.git("rev-parse", "HEAD")
	if _, err := h.svc.Review(context.Background(), h.request(first, "r1")); err != nil {
		t.Fatal(err)
	}
	h.reviewer.resumeErr = &appserver.ServerError{Code: -32600, Message: "session thr_1 is archived. Run `codex unarchive thr_1` to unarchive it first."}
	second := h.repo.commit("feature-2")
	res, err := h.svc.Review(context.Background(), h.request(second, "r2"))
	if err != nil {
		t.Fatalf("round two after archive: %v", err)
	}
	if res.Round != 2 || !strings.Contains(res.Review, "thr_1") {
		t.Fatalf("result = %+v, want round 2 on the stored thread", res)
	}
	if got := h.reviewer.unarchived; len(got) != 1 || got[0] != "thr_1" {
		t.Errorf("unarchived = %v, want [thr_1]", got)
	}
	if len(h.reviewer.resumed) != 1 || len(h.reviewer.started) != 1 {
		t.Errorf("resumed %v started %v; want one successful resume and no replacement thread", h.reviewer.resumed, h.reviewer.started)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "unarchived") {
		t.Errorf("warnings = %v, want one saying the thread was unarchived", res.Warnings)
	}
	st, _ := h.store.Load()
	repo, _ := gitrepo.Open(context.Background(), h.repo.dir)
	wf, _ := st.Get(gitrepo.WorkflowKey(repo.Identity(), "refs/heads/feature"))
	if wf.Round != 2 || len(wf.LastWarnings) != 1 {
		t.Errorf("persisted workflow = %+v, want round 2 with the warning", wf)
	}
}

func TestTransportResumeFailureSkipsUnarchive(t *testing.T) {
	h := newHarness(t)
	first := h.repo.git("rev-parse", "HEAD")
	if _, err := h.svc.Review(context.Background(), h.request(first, "r1")); err != nil {
		t.Fatal(err)
	}
	// The server never answered, so nothing says the thread is archived
	// and an unarchive attempt would be a guess against a dead process.
	h.reviewer.resumeErr = fmt.Errorf("thread/resume: %w", appserver.ErrProcessExited)
	second := h.repo.commit("feature-2")
	_, err := h.svc.Review(context.Background(), h.request(second, "r2"))
	if !errors.Is(err, ErrThreadUnavailable) {
		t.Fatalf("error = %v, want ErrThreadUnavailable", err)
	}
	if len(h.reviewer.unarchived) != 0 {
		t.Errorf("unarchive attempted after a transport failure: %v", h.reviewer.unarchived)
	}
}

func TestCancelledResumeDoesNotUnarchive(t *testing.T) {
	h := newHarness(t)
	first := h.repo.git("rev-parse", "HEAD")
	if _, err := h.svc.Review(context.Background(), h.request(first, "r1")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.reviewer.resumeErr = &appserver.ServerError{Code: -32600, Message: "session thr_1 is archived. Run `codex unarchive thr_1` to unarchive it first."}
	h.reviewer.cancelOnResume = cancel
	second := h.repo.commit("feature-2")
	_, err := h.svc.Review(ctx, h.request(second, "r2"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want the cancellation", err)
	}
	if len(h.reviewer.unarchived) != 0 {
		t.Errorf("an aborted review changed the thread's archival state: %v", h.reviewer.unarchived)
	}
}

func TestNewThreadIsNamedForTheWorkflow(t *testing.T) {
	h := newHarness(t)
	first := h.repo.git("rev-parse", "HEAD")
	res, err := h.svc.Review(context.Background(), h.request(first, "r1"))
	if err != nil {
		t.Fatal(err)
	}
	want := "thr_1:Counterpoint review: " + filepath.Base(h.repo.dir) + " feature"
	if got := h.reviewer.named; len(got) != 1 || got[0] != want {
		t.Errorf("named = %v, want [%s]", got, want)
	}
	if len(res.Warnings) != 0 {
		t.Errorf("warnings = %v, want none", res.Warnings)
	}

	// Naming is cosmetic: a refusal is reported, not fatal, and a resumed
	// thread is not renamed.
	h.reviewer.nameErr = &appserver.ServerError{Code: -32600, Message: "thread names are disabled"}
	second := h.repo.commit("feature-2")
	res, err = h.svc.Review(context.Background(), h.request(second, "r2"))
	if err != nil {
		t.Fatal(err)
	}
	if len(h.reviewer.named) != 1 {
		t.Errorf("resumed thread was renamed: %v", h.reviewer.named)
	}
	if len(res.Warnings) != 0 {
		t.Errorf("warnings = %v, want none on a resumed round", res.Warnings)
	}
	h2 := newHarness(t)
	h2.reviewer.nameErr = h.reviewer.nameErr
	res, err = h2.svc.Review(context.Background(), h2.request(h2.repo.git("rev-parse", "HEAD"), "r1"))
	if err != nil {
		t.Fatalf("review with a refused name: %v", err)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "could not be named") {
		t.Errorf("warnings = %v, want one about the name", res.Warnings)
	}
}

func TestFailedTurnPersistsNothing(t *testing.T) {
	h := newHarness(t)
	tip := h.repo.git("rev-parse", "HEAD")
	h.reviewer.reviewErr = fmt.Errorf("%w: boom", appserver.ErrTurnFailed)
	_, err := h.svc.Review(context.Background(), h.request(tip, "r1"))
	if !errors.Is(err, appserver.ErrTurnFailed) {
		t.Fatalf("error = %v", err)
	}
	if _, statErr := os.Stat(h.store.Path()); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("state written for a failed turn: %v", statErr)
	}
	if h.reviewer.closed != 1 {
		t.Errorf("reviewer not closed after failure")
	}
}

func TestTimeoutInterruptsAndReports(t *testing.T) {
	h := newHarness(t)
	h.svc.timeout = 200 * time.Millisecond
	h.reviewer.blockUntilCtx = true
	tip := h.repo.git("rev-parse", "HEAD")
	start := time.Now()
	_, err := h.svc.Review(context.Background(), h.request(tip, "r1"))
	if !errors.Is(err, ErrTimeout) || !errors.Is(err, appserver.ErrTurnInterrupted) {
		t.Fatalf("error = %v, want ErrTimeout and ErrTurnInterrupted", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Error("timeout not honored")
	}
}

func TestWorkflowLockContentionFailsClearly(t *testing.T) {
	h := newHarness(t)
	held, err := state.AcquireLock(context.Background(), h.workflowLockPath(t), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Release() }()

	tip := h.repo.git("rev-parse", "HEAD")
	_, err = h.svc.Review(context.Background(), h.request(tip, "r1"))
	if !errors.Is(err, state.ErrLocked) || !strings.Contains(err.Error(), "another review of branch refs/heads/feature is in progress") ||
		!strings.Contains(err.Error(), "do not retry: it is still running") || !strings.Contains(err.Error(), "wait for the running round to finish and retry") {
		t.Fatalf("error = %v, want ErrLocked naming the branch and telling the caller what to do", err)
	}
	if h.spawns != 0 {
		t.Error("reviewer spawned while the workflow lock was held elsewhere")
	}
}

// The state lock guards only the file; held elsewhere at the start, the
// review fails before anything is spawned and says the file is busy.
func TestStateLockContentionFailsClearly(t *testing.T) {
	h := newHarness(t)
	held, err := state.AcquireLock(context.Background(), h.store.LockPath(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Release() }()

	tip := h.repo.git("rev-parse", "HEAD")
	_, err = h.svc.Review(context.Background(), h.request(tip, "r1"))
	if !errors.Is(err, state.ErrLocked) || !strings.Contains(err.Error(), "is busy") || !strings.Contains(err.Error(), "retry in ten seconds") {
		t.Fatalf("error = %v, want ErrLocked saying the state file is busy and when to retry", err)
	}
	if h.spawns != 0 {
		t.Error("reviewer spawned while the state lock was held elsewhere")
	}
}

// The state lock is released before setup: the reviewer is spawned after
// Git validation, and at that point the state lock must be free.
func TestStateLockIsNotHeldDuringSetupOrTurn(t *testing.T) {
	h := newHarness(t)
	freeAtSpawn, freeInTurn := false, false
	probe := func() bool {
		l, err := state.AcquireLock(context.Background(), h.store.LockPath(), 0)
		if err != nil {
			return false
		}
		_ = l.Release()
		return true
	}
	h.svc.newReviewer = func(context.Context, []string) (Reviewer, error) {
		h.spawns++
		freeAtSpawn = probe()
		return h.reviewer, nil
	}
	h.reviewer.duringTurn = func(string) { freeInTurn = probe() }
	tip := h.repo.git("rev-parse", "HEAD")
	if _, err := h.svc.Review(context.Background(), h.request(tip, "r1")); err != nil {
		t.Fatal(err)
	}
	if !freeAtSpawn || !freeInTurn {
		t.Errorf("state lock free at spawn=%v, in turn=%v; want both", freeAtSpawn, freeInTurn)
	}
}

// Reviews of two workflows run at the same time: the first is held in its
// turn while the second completes, and both records are in the file.
func TestReviewsOfDifferentWorkflowsRunConcurrently(t *testing.T) {
	a := newHarness(t)
	b := newHarnessOn(t, a.store.Path(), a.svc.checkoutRoot)
	a.reviewer.releaseTurn = make(chan struct{})
	a.reviewer.reviewStarted = make(chan struct{})
	tipA := a.repo.git("rev-parse", "HEAD")
	tipB := b.repo.git("rev-parse", "HEAD")

	type outcome struct {
		res *Result
		err error
	}
	doneA := make(chan outcome, 1)
	go func() {
		res, err := a.svc.Review(context.Background(), a.request(tipA, "a1"))
		doneA <- outcome{res, err}
	}()
	select {
	case <-a.reviewer.reviewStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("review A did not reach its turn")
	}

	resB, err := b.svc.Review(context.Background(), b.request(tipB, "b1"))
	if err != nil {
		t.Fatalf("review B while A is in its turn: %v", err)
	}
	close(a.reviewer.releaseTurn)
	outA := <-doneA
	if outA.err != nil {
		t.Fatalf("review A: %v", outA.err)
	}

	st, err := a.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	wa, okA := st.Get(a.key(t))
	wb, okB := st.Get(b.key(t))
	if !okA || !okB || wa.LastReview != outA.res.Review || wb.LastReview != resB.Review || wa.Round != 1 || wb.Round != 1 {
		t.Errorf("records after concurrent reviews: A=%+v (%v) B=%+v (%v)", wa, okA, wb, okB)
	}
	if a.spawns != 1 || b.spawns != 1 {
		t.Errorf("spawns A=%d B=%d, want 1 and 1", a.spawns, b.spawns)
	}
}

// A second round of the same workflow is refused while the first is in
// its turn, and spawns nothing.
func TestSameWorkflowIsRefusedWhileInProgress(t *testing.T) {
	a := newHarness(t)
	a.reviewer.releaseTurn = make(chan struct{})
	a.reviewer.reviewStarted = make(chan struct{})
	tip := a.repo.git("rev-parse", "HEAD")
	doneA := make(chan error, 1)
	go func() {
		_, err := a.svc.Review(context.Background(), a.request(tip, "a1"))
		doneA <- err
	}()
	select {
	case <-a.reviewer.reviewStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("review A did not reach its turn")
	}

	second := &fakeReviewer{}
	spawns := 0
	svc2 := New(Options{Store: state.NewStore(a.store.Path()), Logger: a.svc.log, CheckoutRoot: a.svc.checkoutRoot,
		NewReviewer: func(context.Context, []string) (Reviewer, error) { spawns++; return second, nil }})
	_, err := svc2.Review(context.Background(), a.request(tip, "a2"))
	if !errors.Is(err, state.ErrLocked) || spawns != 0 {
		t.Errorf("second round: error = %v, spawns = %d; want ErrLocked and no spawn", err, spawns)
	}
	close(a.reviewer.releaseTurn)
	if err := <-doneA; err != nil {
		t.Fatalf("review A: %v", err)
	}
}

// A foreign record written while a review is in its turn survives that
// review's final save.
func TestFinalSaveKeepsRecordsWrittenMeanwhile(t *testing.T) {
	a := newHarness(t)
	a.reviewer.releaseTurn = make(chan struct{})
	a.reviewer.reviewStarted = make(chan struct{})
	tip := a.repo.git("rev-parse", "HEAD")
	doneA := make(chan error, 1)
	go func() {
		_, err := a.svc.Review(context.Background(), a.request(tip, "a1"))
		doneA <- err
	}()
	select {
	case <-a.reviewer.reviewStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("review A did not reach its turn")
	}

	other := state.NewStore(a.store.Path())
	st, err := other.Load()
	if err != nil {
		t.Fatal(err)
	}
	foreign := state.Workflow{ThreadID: "thr_x", LastCommit: strings.Repeat("c", 40), LastBase: strings.Repeat("b", 40), LastRequestHash: "hx", Round: 7, LastReview: "foreign"}
	st.Put("foreign-workflow", foreign)
	if err := other.Save(st); err != nil {
		t.Fatal(err)
	}
	close(a.reviewer.releaseTurn)
	if err := <-doneA; err != nil {
		t.Fatalf("review A: %v", err)
	}

	st, err = a.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	got, ok := st.Get("foreign-workflow")
	if !ok || !got.SameReplayFields(foreign) {
		t.Errorf("foreign record after A's save = %+v (%v), want it unchanged", got, ok)
	}
	if _, ok := st.Get(a.key(t)); !ok {
		t.Error("A's record missing")
	}
}

// A change to this workflow's own record by a writer that bypassed the
// workflow lock refuses the final save and leaves the file as that writer
// left it.
func TestFinalSaveRefusesWhenOwnRecordChanged(t *testing.T) {
	a := newHarness(t)
	tip := a.repo.git("rev-parse", "HEAD")
	if _, err := a.svc.Review(context.Background(), a.request(tip, "a1")); err != nil {
		t.Fatal(err)
	}
	// A fresh reviewer for the gated round: the start signal fires once
	// per reviewer, and round one already used this one.
	a.reviewer = &fakeReviewer{releaseTurn: make(chan struct{}), reviewStarted: make(chan struct{})}
	doneA := make(chan error, 1)
	go func() {
		_, err := a.svc.Review(context.Background(), a.request(tip, "a2"))
		doneA <- err
	}()
	select {
	case <-a.reviewer.reviewStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("review A did not reach its turn")
	}

	other := state.NewStore(a.store.Path())
	st, err := other.Load()
	if err != nil {
		t.Fatal(err)
	}
	wf, _ := st.Get(a.key(t))
	wf.LastReview = "rewritten by a foreign writer"
	st.Put(a.key(t), wf)
	if err := other.Save(st); err != nil {
		t.Fatal(err)
	}
	close(a.reviewer.releaseTurn)
	err = <-doneA
	if !errors.Is(err, ErrStateInvalid) || !strings.Contains(err.Error(), "changed during the review") {
		t.Fatalf("error = %v, want ErrStateInvalid for a record changed during the review", err)
	}
	st, err = a.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := st.Get(a.key(t)); got.LastReview != "rewritten by a foreign writer" || got.Round != 1 {
		t.Errorf("record after refused save = %+v; want the foreign writer's version", got)
	}
}

// Another review's second-stage size-pressure eviction clears this
// in-flight workflow's history. The final save honors it: the round is
// recorded, nothing older is resurrected, and no conflict is reported.
func TestFinalSaveHonorsConcurrentHistoryEviction(t *testing.T) {
	a := newHarness(t)
	tip := a.repo.git("rev-parse", "HEAD")
	for i := 1; i <= 3; i++ {
		a.reviewer.reviewText = fmt.Sprintf("verdict %d", i)
		if _, err := a.svc.Review(context.Background(), a.request(tip, fmt.Sprintf("a%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	if wf := a.workflow(t); len(wf.History) != 2 {
		t.Fatalf("fixture: history has %d records, want 2", len(wf.History))
	}
	a.reviewer = &fakeReviewer{reviewText: "verdict 4", releaseTurn: make(chan struct{}), reviewStarted: make(chan struct{})}
	doneA := make(chan error, 1)
	go func() {
		_, err := a.svc.Review(context.Background(), a.request(tip, "a4"))
		doneA <- err
	}()
	select {
	case <-a.reviewer.reviewStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("review A did not reach its turn")
	}

	// Another process's eviction: every workflow's history cleared, replay
	// fields untouched.
	other := state.NewStore(a.store.Path())
	st, err := other.Load()
	if err != nil {
		t.Fatal(err)
	}
	wf, _ := st.Get(a.key(t))
	wf.History = nil
	st.Put(a.key(t), wf)
	if err := other.Save(st); err != nil {
		t.Fatal(err)
	}
	close(a.reviewer.releaseTurn)
	if err := <-doneA; err != nil {
		t.Fatalf("review A after a concurrent eviction: %v", err)
	}
	got := a.workflow(t)
	if got.Round != 4 || got.LastReview != "verdict 4" || len(got.History) != 1 || got.History[0].Round != 3 || got.History[0].Review != "verdict 3" {
		t.Errorf("record after eviction = %+v; want round 4 with only round 3 retained", got)
	}
}

// The state lock held by another process when a review completes, for
// less than the final wait, delays the save without failing it.
func TestFinalSaveWaitsForTheStateLock(t *testing.T) {
	a := newHarness(t)
	a.reviewer.releaseTurn = make(chan struct{})
	a.reviewer.reviewStarted = make(chan struct{})
	tip := a.repo.git("rev-parse", "HEAD")
	doneA := make(chan error, 1)
	go func() {
		_, err := a.svc.Review(context.Background(), a.request(tip, "a1"))
		doneA <- err
	}()
	select {
	case <-a.reviewer.reviewStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("review A did not reach its turn")
	}
	held, err := state.AcquireLock(context.Background(), a.store.LockPath(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	close(a.reviewer.releaseTurn)
	time.Sleep(3 * state.LockWait / 2) // longer than the start-phase wait
	_ = held.Release()
	if err := <-doneA; err != nil {
		t.Fatalf("review A with the state lock briefly held at the end: %v", err)
	}
	if _, ok := a.workflow(t), true; !ok {
		t.Error("record missing")
	}
}

func TestValidationErrorsSpawnNothing(t *testing.T) {
	h := newHarness(t)
	tip := h.repo.git("rev-parse", "HEAD")
	cases := map[string]Request{
		"missing notes":  h.request(tip, ""),
		"primary branch": {Repo: h.repo.dir, Branch: "main", Commit: "HEAD", BranchNotes: "n"},
		"not tip":        h.request(h.repo.git("rev-parse", "HEAD~1"), "n"),
		"relative repo":  {Repo: "relative", Branch: "feature", Commit: tip, BranchNotes: "n"},
	}
	for name, req := range cases {
		if _, err := h.svc.Review(context.Background(), req); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
	if h.spawns != 0 {
		t.Errorf("reviewer spawned %d times for invalid requests", h.spawns)
	}
}

func TestWarningsAreReturnedAndPersisted(t *testing.T) {
	h := newHarness(t)
	h.reviewer.warnings = []string{"declined app-server request x"}
	tip := h.repo.git("rev-parse", "HEAD")
	res, err := h.svc.Review(context.Background(), h.request(tip, "r1"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) != 1 {
		t.Errorf("warnings = %v", res.Warnings)
	}
	again, _ := h.svc.Review(context.Background(), h.request(tip, "r1"))
	if !again.Replayed || len(again.Warnings) != 1 {
		t.Errorf("replayed warnings = %v", again.Warnings)
	}
}

func TestMovedMergeBaseIsANewRound(t *testing.T) {
	h := newHarness(t)
	tip := h.repo.git("rev-parse", "HEAD")
	if _, err := h.svc.Review(context.Background(), h.request(tip, "notes")); err != nil {
		t.Fatal(err)
	}
	// Advance the primary branch without touching the feature tip, then
	// come back; the reviewed diff changed even though tip and notes did not.
	h.repo.git("checkout", "--quiet", "main")
	h.repo.commit("main-2")
	h.repo.git("merge", "--quiet", "--no-ff", "--no-edit", "feature")
	mainTip := h.repo.git("rev-parse", "HEAD")
	h.repo.git("checkout", "--quiet", "feature")

	res, err := h.svc.Review(context.Background(), h.request(tip, "notes"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Replayed || res.Round != 2 || res.Base != tip {
		t.Errorf("after primary moved to %s: replayed=%v round=%d base=%s", mainTip, res.Replayed, res.Round, res.Base)
	}
}

func TestIncompleteStoredWorkflowFailsClosed(t *testing.T) {
	complete := func(tip, hash string) state.Workflow {
		return state.Workflow{ThreadID: "thr_1", LastCommit: tip, LastBase: strings.Repeat("b", 40), LastRequestHash: hash, Round: 1, LastReview: "prior review"}
	}
	cases := map[string]func(w *state.Workflow){
		"thread_id":         func(w *state.Workflow) { w.ThreadID = "" },
		"last_commit":       func(w *state.Workflow) { w.LastCommit = "" },
		"last_base":         func(w *state.Workflow) { w.LastBase = "" },
		"last_request_hash": func(w *state.Workflow) { w.LastRequestHash = "" },
		"last_review":       func(w *state.Workflow) { w.LastReview = "" },
		"round":             func(w *state.Workflow) { w.Round = 0 },
		"last_base id":      func(w *state.Workflow) { w.LastBase = "b" },
		"history round": func(w *state.Workflow) {
			w.History = []state.HistoryRecord{{Round: 5, Commit: w.LastCommit, Base: w.LastBase, Review: "prior review"}}
		},
		"history id": func(w *state.Workflow) {
			w.Round = 2
			w.History = []state.HistoryRecord{{Round: 1, Commit: "thr_1", Base: w.LastBase, Review: "prior review"}}
		},
	}
	for field, damage := range cases {
		t.Run(field, func(t *testing.T) {
			h := newHarness(t)
			tip := h.repo.git("rev-parse", "HEAD")
			repo, _ := gitrepo.Open(context.Background(), h.repo.dir)
			key := gitrepo.WorkflowKey(repo.Identity(), "refs/heads/feature")
			// The stored hash matches the request so that a damaged review
			// would otherwise replay, and a damaged hash would otherwise run.
			target, _ := repo.ValidateTarget(context.Background(), "feature", tip, "")
			hash := state.Request{Identity: repo.Identity(), BranchRef: "refs/heads/feature", Commit: tip, Base: target.Base, BranchNotes: "notes"}.Hash()
			wf := complete(tip, hash)
			damage(&wf)
			st, _ := h.store.Load()
			st.Put(key, wf)
			if err := h.store.Save(st); err != nil {
				t.Fatal(err)
			}

			res, err := h.svc.Review(context.Background(), h.request(tip, "notes"))
			if !errors.Is(err, ErrStateInvalid) || !strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), h.store.Path()) {
				t.Fatalf("error = %v (result %+v), want ErrStateInvalid naming the workflow and state file", err, res)
			}
			if strings.Contains(err.Error(), "prior review") || strings.Contains(err.Error(), "thr_1") {
				t.Errorf("error echoes stored values: %v", err)
			}
			if h.spawns != 0 {
				t.Error("a Codex turn was attempted on incomplete state")
			}
		})
	}
}

func TestSetupTimeoutCoversThreadCalls(t *testing.T) {
	for _, resume := range []bool{false, true} {
		h := newHarness(t)
		tip := h.repo.git("rev-parse", "HEAD")
		if resume {
			if _, err := h.svc.Review(context.Background(), h.request(tip, "r1")); err != nil {
				t.Fatal(err)
			}
			tip = h.repo.commit("feature-2")
		}
		h.svc.setupTimeout = 200 * time.Millisecond
		h.reviewer.stallSetup = true
		before := h.reviewer.closed

		start := time.Now()
		_, err := h.svc.Review(context.Background(), h.request(tip, "r2"))
		if !errors.Is(err, ErrSetupTimeout) {
			t.Fatalf("resume=%v: error = %v, want ErrSetupTimeout", resume, err)
		}
		if errors.Is(err, ErrThreadUnavailable) {
			t.Errorf("resume=%v: error = %v; a transient setup timeout must not claim the thread is unavailable", resume, err)
		}
		if time.Since(start) > 5*time.Second {
			t.Errorf("resume=%v: setup stall not bounded", resume)
		}
		if h.reviewer.closed != before+1 {
			t.Errorf("resume=%v: reviewer not closed after setup timeout", resume)
		}
		if l, err := state.AcquireLock(context.Background(), h.workflowLockPath(t), time.Second); err != nil {
			t.Errorf("resume=%v: workflow lock not released: %v", resume, err)
		} else {
			_ = l.Release()
		}
	}
}

func TestOversizedBranchNotesAreRejected(t *testing.T) {
	h := newHarness(t)
	tip := h.repo.git("rev-parse", "HEAD")
	_, err := h.svc.Review(context.Background(), h.request(tip, strings.Repeat("n", MaxBranchNotesBytes+1)))
	if !errors.Is(err, ErrInvalidRequest) || h.spawns != 0 {
		t.Fatalf("error = %v, spawns = %d; want ErrInvalidRequest and no spawn", err, h.spawns)
	}
}

// lockProbeReviewer records, when closed, whether the workflow lock was
// still held: Close must run before the lock is released.
type lockProbeReviewer struct {
	fakeReviewer
	lockPath    string
	heldOnClose bool
}

func (l *lockProbeReviewer) Close() {
	_, err := state.AcquireLock(context.Background(), l.lockPath, 0)
	l.heldOnClose = errors.Is(err, state.ErrLocked)
	l.fakeReviewer.Close()
}

func TestCancellationClosesReviewerBeforeReleasingLock(t *testing.T) {
	h := newHarness(t)
	probe := &lockProbeReviewer{lockPath: h.workflowLockPath(t)}
	probe.blockUntilCtx = true
	probe.reviewStarted = make(chan struct{})
	h.svc.newReviewer = func(context.Context, []string) (Reviewer, error) { return probe, nil }
	tip := h.repo.git("rev-parse", "HEAD")

	// Cancel only once the review is actually in progress, so the
	// cancellation exercises the turn path rather than setup.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-probe.reviewStarted:
			cancel()
		case <-ctx.Done(): // the test ended first; nothing to wait for
		}
	}()
	_, err := h.svc.Review(ctx, h.request(tip, "r1"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if probe.closed != 1 || !probe.heldOnClose {
		t.Errorf("closed=%d heldOnClose=%v; want the reviewer closed while the lock was still held", probe.closed, probe.heldOnClose)
	}
	if l, err := state.AcquireLock(context.Background(), h.workflowLockPath(t), time.Second); err != nil {
		t.Errorf("workflow lock not released after cancellation: %v", err)
	} else {
		_ = l.Release()
	}
}

func TestUnincrementableRoundFailsClosed(t *testing.T) {
	h := newHarness(t)
	tip := h.repo.git("rev-parse", "HEAD")
	repo, _ := gitrepo.Open(context.Background(), h.repo.dir)
	key := gitrepo.WorkflowKey(repo.Identity(), "refs/heads/feature")
	st, _ := h.store.Load()
	st.Put(key, state.Workflow{ThreadID: "thr_1", LastCommit: tip, LastBase: strings.Repeat("b", 40), LastRequestHash: "h", Round: math.MaxInt, LastReview: "r"})
	if err := h.store.Save(st); err != nil {
		t.Fatal(err)
	}

	_, err := h.svc.Review(context.Background(), h.request(h.repo.commit("feature-2"), "r2"))
	if !errors.Is(err, ErrStateInvalid) || !strings.Contains(err.Error(), "incremented") {
		t.Fatalf("error = %v, want ErrStateInvalid about the round", err)
	}
	if h.spawns != 0 {
		t.Error("a Codex turn was attempted with an unincrementable round")
	}
	reloaded, _ := h.store.Load()
	if wf, _ := reloaded.Get(key); wf.Round != math.MaxInt {
		t.Errorf("state changed: round %d", wf.Round)
	}
}

// buildRequest is request with the build flag set.
func (h *harness) buildRequest(commit, notes string) Request {
	r := h.request(commit, notes)
	r.Build = true
	return r
}

// gitIn runs a Git command in dir for assertions about a checkout.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = cleanGitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git -C %s %s: %v\n%s", dir, strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestBuildRoundRunsInADisposableCheckout(t *testing.T) {
	h := newHarness(t)
	commit := h.repo.git("rev-parse", "HEAD")
	var seenCwd string
	h.reviewer.duringSetup = func(cwd string) {
		seenCwd = cwd
		if _, err := os.Stat(filepath.Join(filepath.Dir(cwd), "tmp")); err != nil {
			t.Errorf("temp dir missing beside the checkout while the thread exists: %v", err)
		}
		if head := gitIn(t, cwd, "rev-parse", "HEAD"); head != commit {
			t.Errorf("checkout HEAD = %s, want %s", head, commit)
		}
	}
	res, err := h.svc.Review(context.Background(), h.buildRequest(commit, "build me"))
	if err != nil {
		t.Fatalf("build round: %v", err)
	}
	if seenCwd == "" || seenCwd == h.repo.dir || !strings.HasPrefix(seenCwd, h.svc.checkoutRoot) {
		t.Fatalf("thread cwd = %q, want a checkout under %s and not the worktree", seenCwd, h.svc.checkoutRoot)
	}
	if _, err := os.Stat(seenCwd); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("checkout %s still exists after the review: %v", seenCwd, err)
	}
	cacheDir := filepath.Join(filepath.Dir(seenCwd), "cache")
	tmpDir := filepath.Join(filepath.Dir(seenCwd), "tmp")
	if _, err := os.Stat(cacheDir); err != nil {
		t.Errorf("cache dir %s missing after the review: %v", cacheDir, err)
	}
	if _, err := os.Stat(tmpDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("temp dir %s still exists after the review: %v", tmpDir, err)
	}
	sb := h.reviewer.sandboxes[0]
	if !sb.Build || len(sb.WritableRoots) != 2 || sb.WritableRoots[0] != cacheDir || sb.WritableRoots[1] != tmpDir {
		t.Errorf("sandbox = %+v, want build with the cache and temp dirs as the roots", sb)
	}
	args := strings.Join(h.reviewer.extraArgs[0], " ")
	if !strings.Contains(args, "sandbox_workspace_write.writable_roots=[") || !strings.Contains(args, "TMPDIR=") {
		t.Errorf("reviewer args %q lack the sandbox overrides", args)
	}
	inst := h.reviewer.instructions[0]
	if !strings.Contains(inst, "disposable checkout") || !strings.Contains(inst, seenCwd) || !strings.Contains(inst, cacheDir) {
		t.Errorf("prompt does not describe the checkout:\n%s", inst)
	}
	if len(res.Warnings) != 0 {
		t.Errorf("warnings = %v, want none", res.Warnings)
	}
	if status := h.repo.git("status", "--porcelain"); status != "" {
		t.Errorf("worktree modified by a build review:\n%s", status)
	}

	// Identical build request replays; the same commit and notes without
	// the flag is a new, read-only round on the same thread.
	h.reviewer.duringSetup = nil
	replay, err := h.svc.Review(context.Background(), h.buildRequest(commit, "build me"))
	if err != nil || !replay.Replayed {
		t.Fatalf("replay = %+v, %v", replay, err)
	}
	ro, err := h.svc.Review(context.Background(), h.request(commit, "build me"))
	if err != nil || ro.Replayed || ro.Round != 2 {
		t.Fatalf("read-only round = %+v, %v; want a new round 2", ro, err)
	}
	if got := h.reviewer.resumed; len(got) != 1 || !strings.HasSuffix(got[0], "@"+h.repo.dir) {
		t.Errorf("resumed = %v, want one resume on the worktree", got)
	}
	if sb := h.reviewer.sandboxes[1]; sb.Build || h.reviewer.extraArgs[1] != nil {
		t.Errorf("read-only round used build settings: %+v %v", sb, h.reviewer.extraArgs[1])
	}
}

func TestBuildCheckoutIsRemovedWhenTheTurnFails(t *testing.T) {
	h := newHarness(t)
	h.reviewer.reviewErr = errors.New("turn failed")
	var cwd string
	h.reviewer.duringSetup = func(c string) { cwd = c }
	if _, err := h.svc.Review(context.Background(), h.buildRequest(h.repo.git("rev-parse", "HEAD"), "n")); err == nil {
		t.Fatal("expected the turn failure")
	}
	if cwd == "" {
		t.Fatal("thread was never started")
	}
	if _, err := os.Stat(cwd); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("checkout survived a failed turn: %v", err)
	}
}

func TestBuildCheckoutIsRemovedOnCancellation(t *testing.T) {
	h := newHarness(t)
	h.reviewer.blockUntilCtx = true
	h.reviewer.reviewStarted = make(chan struct{})
	var cwd string
	h.reviewer.duringSetup = func(c string) { cwd = c }
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-h.reviewer.reviewStarted
		cancel()
	}()
	_, err := h.svc.Review(ctx, h.buildRequest(h.repo.git("rev-parse", "HEAD"), "n"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want cancellation", err)
	}
	if _, err := os.Stat(cwd); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("checkout survived cancellation: %v", err)
	}
	if h.reviewer.closed != 1 {
		t.Errorf("reviewer closed %d times, want 1", h.reviewer.closed)
	}
}

func TestBuildRoundReportsTrackedFilesTheReviewerChanged(t *testing.T) {
	h := newHarness(t)
	h.reviewer.duringTurn = func(cwd string) {
		// The test repository's commits write feature-1 style files; append
		// to whichever tracked file comes first.
		name := strings.Split(gitIn(t, cwd, "ls-files"), "\n")[0]
		f, err := os.OpenFile(filepath.Join(cwd, name), os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString("reviewer edit\n")
		_ = f.Close()
	}
	res, err := h.svc.Review(context.Background(), h.buildRequest(h.repo.git("rev-parse", "HEAD"), "n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "changed 1 tracked file") {
		t.Errorf("warnings = %v, want one about the changed tracked file", res.Warnings)
	}
	st, _ := h.store.Load()
	repo, _ := gitrepo.Open(context.Background(), h.repo.dir)
	if wf, _ := st.Get(gitrepo.WorkflowKey(repo.Identity(), "refs/heads/feature")); len(wf.LastWarnings) != 1 {
		t.Errorf("persisted warnings = %v, want the integrity warning", wf.LastWarnings)
	}
}

func TestReadOnlyRoundTouchesNoScratch(t *testing.T) {
	h := newHarness(t)
	if _, err := h.svc.Review(context.Background(), h.request(h.repo.git("rev-parse", "HEAD"), "n")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(h.svc.checkoutRoot); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("read-only review created the scratch root: %v", err)
	}
	if h.reviewer.extraArgs[0] != nil || h.reviewer.sandboxes[0].Build {
		t.Errorf("read-only review used build settings")
	}
	if strings.Contains(h.reviewer.instructions[0], "disposable checkout") {
		t.Error("read-only prompt mentions the checkout")
	}
}

func TestBuildRoundFailsBeforeCodexWhenScratchOverlapsTheRepository(t *testing.T) {
	h := newHarness(t)
	h.svc.checkoutRoot = filepath.Join(h.repo.dir, "scratch")
	_, err := h.svc.Review(context.Background(), h.buildRequest(h.repo.git("rev-parse", "HEAD"), "n"))
	if !errors.Is(err, scratch.ErrRootOverlapsRepository) {
		t.Fatalf("error = %v, want ErrRootOverlapsRepository", err)
	}
	if h.spawns != 0 {
		t.Errorf("app-server spawned %d times for a rejected scratch root", h.spawns)
	}
	if status := h.repo.git("status", "--porcelain"); status != "" {
		t.Errorf("worktree modified:\n%s", status)
	}
}

// The repository's COUNTERPOINT.md is read from the commit under review and
// quoted into the prompt on every round.
func TestProjectInstructionsAreQuotedFromTheCommit(t *testing.T) {
	h := newHarness(t)
	if err := os.WriteFile(filepath.Join(h.repo.dir, gitrepo.InstructionsFile), []byte("Always run make check.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.repo.git("add", "-A")
	h.repo.git("commit", "--quiet", "-m", "instructions")
	tip := h.repo.git("rev-parse", "HEAD")
	for i := 1; i <= 2; i++ {
		if _, err := h.svc.Review(context.Background(), h.request(tip, fmt.Sprintf("notes %d", i))); err != nil {
			t.Fatalf("round %d: %v", i, err)
		}
	}
	block := "<<<COUNTERPOINT.md>>>\nAlways run make check.\n<<<END COUNTERPOINT.md>>>\n"
	for i, instr := range h.reviewer.instructions {
		if !strings.Contains(instr, block) {
			t.Errorf("round %d prompt lacks the quoted instructions:\n%s", i+1, instr)
		}
	}
}

func TestUnusableProjectInstructionsSpawnNothing(t *testing.T) {
	h := newHarness(t)
	if err := os.Symlink("feature-1.txt", filepath.Join(h.repo.dir, gitrepo.InstructionsFile)); err != nil {
		t.Fatal(err)
	}
	h.repo.git("add", "-A")
	h.repo.git("commit", "--quiet", "-m", "symlinked instructions")
	tip := h.repo.git("rev-parse", "HEAD")
	_, err := h.svc.Review(context.Background(), h.request(tip, "n"))
	if !errors.Is(err, gitrepo.ErrInstructionsInvalid) {
		t.Fatalf("err = %v, want ErrInstructionsInvalid", err)
	}
	if h.spawns != 0 {
		t.Errorf("reviewer spawned %d times", h.spawns)
	}
}

// historyRecordBytes must never understate what evicting a record frees
// from the encoded file, or a record could be evicted when the file would
// already fit. Checked against real encodings, including escape-heavy
// text, a placeholder record, and the last record of a history, whose
// removal also drops the history field.
func TestHistoryRecordBytesIsAnUpperBoundOnTheEncodedSize(t *testing.T) {
	oid := strings.Repeat("a", 40)
	reviews := map[string]string{
		"plain":       strings.Repeat("r", 3000),
		"escaped":     strings.Repeat("\"\\\n\t<>&\x01", 500),
		"unicode":     strings.Repeat("é漢字🙂", 400),
		"empty":       "",
		"placeholder": "",
	}
	for name, text := range reviews {
		rec := state.HistoryRecord{Round: 1, Commit: oid, Base: oid, Review: text}
		if name == "placeholder" {
			rec.Omitted = state.OmittedTooLarge
		}
		// Usage is part of the record, so the framing bound must cover
		// its counters too; the largest plausible values are used so the
		// check is against the widest encoding.
		big := state.UsageBreakdown{
			Input: math.MaxInt64, Cached: math.MaxInt64, CacheWrite: math.MaxInt64,
			Output: math.MaxInt64, Reasoning: math.MaxInt64, Total: math.MaxInt64,
		}
		rec.Usage = &state.Usage{Last: big, Total: big}
		for _, alone := range []bool{true, false} {
			history := []state.HistoryRecord{rec}
			if !alone {
				history = append(history, state.HistoryRecord{Round: 2, Commit: oid, Base: oid, Review: "other"})
			}
			with := encodedSize(t, history)
			without := encodedSize(t, history[1:])
			if freed := with - without; freed > historyRecordBytes(rec) {
				t.Errorf("%s alone=%v: evicting frees %d bytes but the estimate is %d", name, alone, freed, historyRecordBytes(rec))
			}
		}
	}
}

// encodedSize is the state file size for one workflow (round 3, so a
// two-record history is valid) with the given history.
func encodedSize(t *testing.T, history []state.HistoryRecord) int {
	t.Helper()
	oid := strings.Repeat("a", 40)
	store := state.NewStore(filepath.Join(t.TempDir(), "state.json"))
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(history) == 0 {
		history = nil
	}
	st.Put("w", state.Workflow{ThreadID: "t", LastCommit: oid, LastBase: oid, LastRequestHash: "h", Round: 3, LastReview: "newest", History: history})
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(store.Path())
	if err != nil {
		t.Fatal(err)
	}
	return int(info.Size())
}

// The eviction loop runs under the state lock and must stop when the
// request is cancelled, leaving the file as it was.
func TestHistoryEvictionHonorsCancellation(t *testing.T) {
	h := newHarness(t)
	tip := h.repo.git("rev-parse", "HEAD")
	if _, err := h.svc.Review(context.Background(), h.request(tip, "one")); err != nil {
		t.Fatal(err)
	}
	st, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	oid := strings.Repeat("e", 40)
	st.Put("other", state.Workflow{ThreadID: "thr_other", LastCommit: oid, LastBase: oid, LastRequestHash: "h", Round: 2, LastReview: "s",
		History: []state.HistoryRecord{{Round: 1, Commit: oid, Base: oid, Review: strings.Repeat("r", 20<<10)}}})
	if err := h.store.Save(st); err != nil {
		t.Fatal(err)
	}
	fillStateTo(t, h.store)
	before, _ := os.Stat(h.store.Path())

	// Reload so the store is in the loaded state, then push it over the
	// limit and ask for a save with a cancelled context.
	st, err = h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	filler, _ := st.Get("filler")
	filler.LastReview += strings.Repeat("x", 4<<10)
	st.Put("filler", filler)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = h.svc.saveEvictingHistory(ctx, st, "filler", "t")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	after, _ := os.Stat(h.store.Path())
	if after.Size() != before.Size() {
		t.Errorf("state file changed from %d to %d bytes under a cancelled context", before.Size(), after.Size())
	}
	if got, _ := loadState(t, h.store).Get("other"); len(got.History) != 1 {
		t.Errorf("other workflow's history evicted despite cancellation: %+v", got)
	}
}

func loadState(t *testing.T, store *state.Store) *state.State {
	t.Helper()
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// With the overshoot just under one record's estimate, exactly one record
// is evicted: the loop must stop as soon as the estimate covers the
// overshoot, not keep going for margin.
func TestHistoryEvictionStopsAsSoonAsTheEstimateCoversTheOvershoot(t *testing.T) {
	h := newHarness(t)
	tip := h.repo.git("rev-parse", "HEAD")
	if _, err := h.svc.Review(context.Background(), h.request(tip, "one")); err != nil {
		t.Fatal(err)
	}
	st := loadState(t, h.store)
	oid := strings.Repeat("e", 40)
	rec := state.HistoryRecord{Round: 1, Commit: oid, Base: oid, Review: strings.Repeat("r", 20<<10)}
	for _, k := range []string{"w-a", "w-b"} {
		st.Put(k, state.Workflow{ThreadID: "thr_" + k, LastCommit: oid, LastBase: oid, LastRequestHash: "h", Round: 2, LastReview: "s", History: []state.HistoryRecord{rec}})
	}
	if err := h.store.Save(st); err != nil {
		t.Fatal(err)
	}
	fillStateTo(t, h.store)

	// Grow the filler by plain bytes, which encode one to one, so the
	// overshoot is exactly growth minus the spare. It is anchored to what
	// evicting the record really frees, not to the estimate: the estimate
	// deliberately overstates, so an overshoot just under it would need a
	// second eviction and this test would stop measuring the loop's
	// arithmetic. 300 bytes under the real figure keeps one eviction
	// sufficient while still exceeding nothing the loop could stop at
	// early.
	st = loadState(t, h.store)
	freedByOneRecord := encodedSize(t, []state.HistoryRecord{rec}) - encodedSize(t, nil)
	over := freedByOneRecord - 300
	filler, _ := st.Get("filler")
	filler.LastReview += strings.Repeat("x", over+stateSpare)
	st.Put("filler", filler)
	if err := h.svc.saveEvictingHistory(context.Background(), st, "filler", "t"); err != nil {
		t.Fatalf("save: %v", err)
	}
	after := loadState(t, h.store)
	a, _ := after.Get("w-a")
	b, _ := after.Get("w-b")
	if kept := len(a.History) + len(b.History); kept != 1 {
		t.Errorf("records kept = %d, want exactly one evicted and one kept", kept)
	}
	if len(a.History) != 0 {
		t.Errorf("tie broken wrongly: w-a should be evicted before w-b, got a=%d b=%d", len(a.History), len(b.History))
	}
}

func TestEffortAccepted(t *testing.T) {
	for _, ok := range []string{"low", "medium", "high", "xhigh"} {
		if !EffortAccepted(ok) {
			t.Errorf("EffortAccepted(%q) = false, want true", ok)
		}
	}
	// The ceiling exists because levels above xhigh on some models enable
	// automatic delegation a reviewer should not adopt implicitly.
	for _, bad := range []string{"max", "ultra", "XHIGH", "", "none", "minimal"} {
		if EffortAccepted(bad) {
			t.Errorf("EffortAccepted(%q) = true, want false", bad)
		}
	}
	if len(AcceptedEfforts()) != 4 {
		t.Errorf("AcceptedEfforts() = %v, want four levels", AcceptedEfforts())
	}
}

func TestNewUsesTheConfiguredEffort(t *testing.T) {
	svc := New(Options{Store: state.NewStore(filepath.Join(t.TempDir(), "state.json")), ReasoningEffort: "low"})
	if svc.effort != "low" {
		t.Errorf("effort = %q, want low", svc.effort)
	}
	svc = New(Options{Store: state.NewStore(filepath.Join(t.TempDir(), "state.json"))})
	if svc.effort != DefaultReasoningEffort {
		t.Errorf("effort with no option = %q, want %q", svc.effort, DefaultReasoningEffort)
	}
}

// The accepted set is policy. A caller that mutated the returned slice
// would change what configuration accepts, so the getter returns a copy.
func TestAcceptedEffortsIsNotMutableByCallers(t *testing.T) {
	got := AcceptedEfforts()
	got[0] = "max"
	if EffortAccepted("max") {
		t.Error("mutating the returned slice changed the accepted set")
	}
	if AcceptedEfforts()[0] != "low" {
		t.Errorf("AcceptedEfforts()[0] = %q after a caller mutated an earlier copy", AcceptedEfforts()[0])
	}
}

// A completed round persists what it cost, and when a later round
// supersedes it the usage moves into the history record with the verdict.
func TestUsageIsPersistedAndMovesIntoHistory(t *testing.T) {
	h := newHarness(t)
	first := h.repo.git("rev-parse", "HEAD")
	res, err := h.svc.Review(context.Background(), h.request(first, "r1"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Usage == nil || res.Usage.Last.Total != 100 {
		t.Fatalf("round one usage = %+v, want the first turn's counters", res.Usage)
	}
	wf, _ := loadState(t, h.store).Get(h.key(t))
	if wf.LastUsage == nil || wf.LastUsage.Last.Total != 100 || wf.LastUsage.Total.Total != 1000 {
		t.Fatalf("stored usage = %+v", wf.LastUsage)
	}

	second := h.repo.commit("feature-2")
	if _, err := h.svc.Review(context.Background(), h.request(second, "r2")); err != nil {
		t.Fatal(err)
	}
	wf, _ = loadState(t, h.store).Get(h.key(t))
	if wf.LastUsage == nil || wf.LastUsage.Last.Total != 200 {
		t.Errorf("round two usage = %+v, want the second turn's counters", wf.LastUsage)
	}
	if len(wf.History) != 1 {
		t.Fatalf("history = %d records, want the superseded round", len(wf.History))
	}
	if u := wf.History[0].Usage; u == nil || u.Last.Total != 100 {
		t.Errorf("superseded round's usage = %+v, want round one's to have moved with its verdict", u)
	}
}

// A replay runs no turn, so it spends nothing and reports nothing; the
// stored record keeps the usage of the round that actually ran.
func TestReplayReportsNoUsage(t *testing.T) {
	h := newHarness(t)
	commit := h.repo.git("rev-parse", "HEAD")
	if _, err := h.svc.Review(context.Background(), h.request(commit, "r1")); err != nil {
		t.Fatal(err)
	}
	res, err := h.svc.Review(context.Background(), h.request(commit, "r1"))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Replayed {
		t.Fatal("second identical request was not replayed")
	}
	if res.Usage != nil {
		t.Errorf("replay reported usage %+v, want none", res.Usage)
	}
	wf, _ := loadState(t, h.store).Get(h.key(t))
	if wf.LastUsage == nil || wf.LastUsage.Last.Total != 100 {
		t.Errorf("replay disturbed the stored usage: %+v", wf.LastUsage)
	}
}

// An app-server that reports no usage leaves it absent, which reads as
// unknown rather than as a round that cost nothing.
func TestNoReportedUsageIsStoredAsAbsent(t *testing.T) {
	h := newHarness(t)
	h.reviewer.noUsage = true
	commit := h.repo.git("rev-parse", "HEAD")
	if _, err := h.svc.Review(context.Background(), h.request(commit, "r1")); err != nil {
		t.Fatal(err)
	}
	wf, _ := loadState(t, h.store).Get(h.key(t))
	if wf.LastUsage != nil {
		t.Errorf("LastUsage = %+v, want nil when the app-server reported none", wf.LastUsage)
	}
}

// Usage that the state file's load-time validation would reject is dropped
// before the save. Persisting it would wedge the workflow: every later
// round fails on the stored record, and only hand-editing the state file
// recovers. The round's telemetry is worth less than the workflow.
func TestUnusableUsageIsDroppedRatherThanPersisted(t *testing.T) {
	h := newHarness(t)
	h.reviewer.forceUsage = &appserver.Usage{
		Last:  appserver.UsageBreakdown{Input: -1, Total: -1},
		Total: appserver.UsageBreakdown{Total: -1},
	}
	first := h.repo.git("rev-parse", "HEAD")
	if _, err := h.svc.Review(context.Background(), h.request(first, "r1")); err != nil {
		t.Fatalf("round one: %v", err)
	}
	wf, _ := loadState(t, h.store).Get(h.key(t))
	if wf.LastUsage != nil {
		t.Errorf("stored unusable usage %+v, want it dropped", wf.LastUsage)
	}
	if bad := wf.InvalidHistory(); bad != "" {
		t.Errorf("stored workflow does not validate: %s", bad)
	}

	// The next round still works, which is the point.
	second := h.repo.commit("feature-2")
	if _, err := h.svc.Review(context.Background(), h.request(second, "r2")); err != nil {
		t.Fatalf("round two after unusable usage: %v", err)
	}
}
