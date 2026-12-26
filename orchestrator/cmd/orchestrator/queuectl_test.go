package main

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// newQueueCtlTestOrchestrator returns a test orchestrator with a private
// stopped-tasks file, so handleQueueStop/handleQueueResume persistence is
// observable without touching the real ~/.local/share/ai-factory.
func newQueueCtlTestOrchestrator(t *testing.T) *orchestrator {
	t.Helper()
	o := newTestOrchestrator(t) // GiteaURL unreachable: label transitions fail best-effort
	o.cfg.StoppedTasksFile = filepath.Join(t.TempDir(), "stopped-tasks.json")
	return o
}

func callQueueStop(o *orchestrator) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	o.handleQueueStop(rec, httptest.NewRequest(http.MethodPost, "/queue/stop", nil))
	return rec
}

func callQueueResume(o *orchestrator) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	o.handleQueueResume(rec, httptest.NewRequest(http.MethodPost, "/queue/resume", nil))
	return rec
}

// queueTask builds a task with every routing field set, so the stop→resume
// round trip is checked against the full struct, not just the key.
func queueTask(key, owner, repo string, index int64) task {
	return task{
		key:              key,
		owner:            owner,
		repo:             repo,
		index:            index,
		title:            "task " + key,
		body:             "body",
		externalFeedback: "upstream feedback for " + key,
		skipArchitect:    true,
		autoMerge:        true,
		isRevision:       true,
		prIndex:          42,
		triggerLabel:     labelAISimpleAuto,
		isDecomposed:     true,
		export:           exportTarget{mode: exportPR, settings: upstreamRepoSettings{Provider: "github", URL: "https://example.com/upstream.git", DefaultExport: exportPR}},
		coderStartLevel:  "coderStartMid",
	}
}

func TestQueueStopDrainsAndPersists(t *testing.T) {
	o := newQueueCtlTestOrchestrator(t)
	tasks := []task{queueTask("fraq/demo#8", "fraq", "demo", 8), queueTask("fraq/demo#9", "fraq", "demo", 9)}
	for _, tk := range tasks {
		if !o.store.try(tk.key) {
			t.Fatalf("dedup try failed for %s", tk.key)
		}
		o.taskQueue.tryEnqueue(tk)
	}

	rec := callQueueStop(o)
	if rec.Code != http.StatusOK {
		t.Fatalf("queue stop: got %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "queue stopped: 2") {
		t.Errorf("queue stop body: got %q, want it to report 2 stopped tasks", rec.Body.String())
	}
	if o.taskQueue.len() != 0 {
		t.Errorf("queue not drained: %d remaining", o.taskQueue.len())
	}
	for _, tk := range tasks {
		if o.store.contains(tk.key) {
			t.Errorf("dedup key %s still held after stop", tk.key)
		}
	}
	got, err := loadStoppedTasks(o.cfg.StoppedTasksFile)
	if err != nil {
		t.Fatalf("load stopped tasks: %v", err)
	}
	if len(got) != 2 || got[0].key != "fraq/demo#8" || got[1].key != "fraq/demo#9" {
		t.Errorf("stopped file: got %+v, want keys demo#8, demo#9", got)
	}
}

func TestQueueStopMergesPreviousBatch(t *testing.T) {
	o := newQueueCtlTestOrchestrator(t)
	prev := queueTask("fraq/demo#7", "fraq", "demo", 7)
	if err := saveStoppedTasks(o.cfg.StoppedTasksFile, []task{prev}); err != nil {
		t.Fatalf("seed stopped file: %v", err)
	}
	cur := queueTask("fraq/demo#8", "fraq", "demo", 8)
	o.store.try(cur.key)
	o.taskQueue.tryEnqueue(cur)

	rec := callQueueStop(o)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "queue stopped: 1") {
		t.Fatalf("queue stop: got %d %q, want 200 with 1 stopped", rec.Code, rec.Body.String())
	}
	got, err := loadStoppedTasks(o.cfg.StoppedTasksFile)
	if err != nil {
		t.Fatalf("load stopped tasks: %v", err)
	}
	if len(got) != 2 || got[0].key != "fraq/demo#7" || got[1].key != "fraq/demo#8" {
		t.Errorf("merged batch: got keys %v, want [demo#7 demo#8]", []string{got[0].key, got[1].key})
	}
}

func TestQueueStopEmptyQueueKeepsNoFile(t *testing.T) {
	o := newQueueCtlTestOrchestrator(t)
	rec := callQueueStop(o)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "queue stopped: 0") {
		t.Fatalf("queue stop on empty queue: got %d %q", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(o.cfg.StoppedTasksFile); !os.IsNotExist(err) {
		t.Errorf("stopped file created for empty stop: %v", err)
	}
}

func TestQueueResumeReEnqueuesFullTask(t *testing.T) {
	o := newQueueCtlTestOrchestrator(t)
	want := []task{queueTask("fraq/demo#8", "fraq", "demo", 8), queueTask("fraq/demo#9", "fraq", "demo", 9)}
	if err := saveStoppedTasks(o.cfg.StoppedTasksFile, want); err != nil {
		t.Fatalf("seed stopped file: %v", err)
	}
	// Pause markers left by the aistop echoes must not drop the resumed tasks.
	for _, tk := range want {
		o.markPaused(tk.key)
	}

	rec := callQueueResume(o)
	if rec.Code != http.StatusOK {
		t.Fatalf("queue resume: got %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "queue resumed: 2 task(s) re-queued, 0 skipped") {
		t.Errorf("queue resume body: got %q", rec.Body.String())
	}
	got := o.taskQueue.drain()
	if len(got) != 2 {
		t.Fatalf("queue holds %d resumed tasks, want 2", len(got))
	}
	for i := range got {
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Errorf("resumed task %d mismatch:\n got %+v\nwant %+v", i, got[i], want[i])
		}
	}
	for _, tk := range want {
		if o.takePaused(tk.key) {
			t.Errorf("pause marker for %s survived resume", tk.key)
		}
		if !o.store.contains(tk.key) {
			t.Errorf("dedup key %s not held after resume enqueue", tk.key)
		}
	}
	if _, err := os.Stat(o.cfg.StoppedTasksFile); !os.IsNotExist(err) {
		t.Errorf("stopped file not removed after resume: %v", err)
	}
}

func TestQueueResumeSkipsTrackedKeys(t *testing.T) {
	o := newQueueCtlTestOrchestrator(t)
	tk := queueTask("fraq/demo#8", "fraq", "demo", 8)
	if err := saveStoppedTasks(o.cfg.StoppedTasksFile, []task{tk}); err != nil {
		t.Fatalf("seed stopped file: %v", err)
	}
	// A human re-triggered the issue: its key is already tracked.
	if !o.store.try(tk.key) {
		t.Fatal("dedup try failed")
	}

	rec := callQueueResume(o)
	if rec.Code != http.StatusOK {
		t.Fatalf("queue resume: got %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "queue resumed: 0 task(s) re-queued, 1 skipped") {
		t.Errorf("queue resume body: got %q, want 0 re-queued / 1 skipped", rec.Body.String())
	}
	if o.taskQueue.len() != 0 {
		t.Errorf("tracked task was re-enqueued anyway: %d in queue", o.taskQueue.len())
	}
	if !o.store.contains(tk.key) {
		t.Error("resume released the dedup key of a tracked task")
	}
	if _, err := os.Stat(o.cfg.StoppedTasksFile); !os.IsNotExist(err) {
		t.Errorf("stopped file not removed after resume: %v", err)
	}
}

// TestQueueResumeKeepsOverflowTasks: a task that does not fit into a full
// queue must release its dedup key, leave Gitea labels untouched (no trigger
// label echo that could re-queue a degraded payload-built task) and stay in
// the stopped-tasks file for the next airesume.
func TestQueueResumeKeepsOverflowTasks(t *testing.T) {
	var mu sync.Mutex
	var labelAdds, labelRemoves []string // "<issueIndex>:<labelID>"
	gitea := httptest.NewServer(giteaVersionHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		rest, isIssue := strings.CutPrefix(r.URL.Path, "/api/v1/repos/fraq/demo/issues/")
		idxStr, op, _ := strings.Cut(rest, "/")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/fraq/demo/labels":
			_, _ = w.Write([]byte(`[{"id": 1, "name": "` + labelAIPaused + `"}, {"id": 2, "name": "` + labelAISimpleAuto + `"}]`))
		case isIssue && r.Method == http.MethodPost && op == "labels":
			var opt struct {
				Labels []int64 `json:"labels"`
			}
			_ = json.UnmarshalRead(r.Body, &opt)
			n, _ := strconv.Atoi(idxStr)
			mu.Lock()
			for _, id := range opt.Labels {
				labelAdds = append(labelAdds, fmt.Sprintf("%d:%d", n, id))
			}
			mu.Unlock()
			_, _ = w.Write([]byte(`[]`))
		case isIssue && r.Method == http.MethodDelete && strings.HasPrefix(op, "labels/"):
			n, _ := strconv.Atoi(idxStr)
			id, _ := strconv.Atoi(strings.TrimPrefix(op, "labels/"))
			mu.Lock()
			labelRemoves = append(labelRemoves, fmt.Sprintf("%d:%d", n, id))
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(gitea.Close)

	o := newTestOrchestratorWithGitea(t, gitea.URL)
	o.cfg.StoppedTasksFile = filepath.Join(t.TempDir(), "stopped-tasks.json")

	// Fill the queue leaving exactly one slot: the first stopped task fits,
	// the second overflows.
	for i := range taskQueueBuffer - 1 {
		o.taskQueue.tryEnqueue(queueTask(fmt.Sprintf("fraq/demo#%d", 100+i), "fraq", "demo", int64(100+i)))
	}
	fits, overflow := queueTask("fraq/demo#8", "fraq", "demo", 8), queueTask("fraq/demo#9", "fraq", "demo", 9)
	if err := saveStoppedTasks(o.cfg.StoppedTasksFile, []task{fits, overflow}); err != nil {
		t.Fatalf("seed stopped file: %v", err)
	}

	rec := callQueueResume(o)
	if rec.Code != http.StatusOK {
		t.Fatalf("queue resume: got %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "queue resumed: 1 task(s) re-queued, 1 skipped") {
		t.Errorf("queue resume body: got %q", rec.Body.String())
	}

	// The fitting task is queued with its full struct and holds its dedup key.
	drained := o.taskQueue.drain()
	if len(drained) == 0 {
		t.Fatal("queue is empty; the fitting task was not re-queued")
	}
	last := drained[len(drained)-1]
	if !reflect.DeepEqual(last, fits) {
		t.Errorf("queued task mismatch:\n got %+v\nwant %+v", last, fits)
	}
	if !o.store.contains(fits.key) {
		t.Error("dedup key of the re-queued task was released")
	}

	// The overflowing task released its key and stayed in the stopped file.
	if o.store.contains(overflow.key) {
		t.Error("overflow task kept its dedup key")
	}
	got, err := loadStoppedTasks(o.cfg.StoppedTasksFile)
	if err != nil {
		t.Fatalf("load stopped tasks: %v", err)
	}
	if len(got) != 1 || got[0].key != overflow.key {
		t.Errorf("stopped file: got %+v, want only %s", got, overflow.key)
	}

	mu.Lock()
	adds, removes := slices.Clone(labelAdds), slices.Clone(labelRemoves)
	mu.Unlock()
	if !slices.Contains(adds, "8:2") {
		t.Errorf("re-queued task must get its trigger label back, adds = %v", adds)
	}
	for _, entry := range append(adds, removes...) {
		if strings.HasPrefix(entry, "9:") {
			t.Errorf("overflow task issue #9 must not be touched by resume, got %s", entry)
		}
	}
}

// TestQueueResumeParallelStopNotClobbered: a handleQueueStop that runs while
// handleQueueResume is blocked in wg.Wait() persists its drained batch to the
// stopped-tasks file; the resume's final write must merge with the on-disk
// contents instead of overwriting (or deleting) them.
func TestQueueResumeParallelStopNotClobbered(t *testing.T) {
	blocked := make(chan struct{})
	release := make(chan struct{})
	gitea := httptest.NewServer(giteaVersionHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/fraq/demo/labels":
			_, _ = w.Write([]byte(`[{"id": 1, "name": "` + labelAIPaused + `"}, {"id": 2, "name": "` + labelAISimpleAuto + `"}, {"id": 3, "name": "` + labelAIInProgress + `"}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/fraq/demo/issues/9":
			_, _ = w.Write([]byte(`{"number": 9, "labels": []}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/fraq/demo/issues/8/comments":
			// Hold only the resume's own "▶️ снята с паузы" comment so the resume
			// sits in wg.Wait() while the test runs a parallel queue stop. The
			// stop's "⏸️ на паузу" notice has a different body and goes through
			// immediately — gating every comment here would deadlock the stop
			// behind the same gate (sync.Once blocks later callers too).
			body, _ := io.ReadAll(r.Body)
			if bytes.Contains(body, []byte("▶")) {
				close(blocked)
				<-release
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id": 1}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(gitea.Close)

	o := newTestOrchestratorWithGitea(t, gitea.URL)
	o.cfg.StoppedTasksFile = filepath.Join(t.TempDir(), "stopped-tasks.json")

	a := queueTask("fraq/demo#8", "fraq", "demo", 8)
	if err := saveStoppedTasks(o.cfg.StoppedTasksFile, []task{a}); err != nil {
		t.Fatalf("seed stopped file: %v", err)
	}

	resumeDone := make(chan *httptest.ResponseRecorder, 1)
	go func() { resumeDone <- callQueueResume(o) }()

	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("resume never reached the blocking comment")
	}
	// A parallel aistop drains the re-queued task plus a fresh one and persists
	// both while the resume is still in wg.Wait().
	b := queueTask("fraq/demo#9", "fraq", "demo", 9)
	o.taskQueue.tryEnqueue(b)
	if rec := callQueueStop(o); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "queue stopped: 2") {
		t.Fatalf("queue stop: got %d %q, want 200 with 2 stopped", rec.Code, rec.Body.String())
	}
	close(release)

	rec := <-resumeDone
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "1 task(s) re-queued, 0 skipped") {
		t.Fatalf("queue resume: got %d %q, want 200 with 1 re-queued", rec.Code, rec.Body.String())
	}
	got, err := loadStoppedTasks(o.cfg.StoppedTasksFile)
	if err != nil {
		t.Fatalf("load stopped tasks: %v", err)
	}
	keys := make([]string, 0, len(got))
	for _, tk := range got {
		keys = append(keys, tk.key)
	}
	slices.Sort(keys)
	if !slices.Equal(keys, []string{"fraq/demo#8", "fraq/demo#9"}) {
		t.Errorf("stopped file after parallel stop: got %v, want both tasks kept", keys)
	}
	if o.taskQueue.len() != 0 {
		t.Errorf("queue not drained by the parallel stop: %d remaining", o.taskQueue.len())
	}
}

func TestQueueResumeNothingToResume(t *testing.T) {
	o := newQueueCtlTestOrchestrator(t)
	rec := callQueueResume(o)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "nothing to resume") {
		t.Fatalf("queue resume without file: got %d %q", rec.Code, rec.Body.String())
	}
}

func TestQueueStopResumeRejectWhileDraining(t *testing.T) {
	o := newQueueCtlTestOrchestrator(t)
	o.draining.Store(true)
	if rec := callQueueStop(o); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("queue stop while draining: got %d, want 503", rec.Code)
	}
	if rec := callQueueResume(o); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("queue resume while draining: got %d, want 503", rec.Code)
	}
}

func TestStoppedTaskRoundTrip(t *testing.T) {
	in := queueTask("fraq/demo#8", "fraq", "demo", 8)
	out := toStoppedTask(in).task()
	if !reflect.DeepEqual(in, out) {
		t.Errorf("stopped-task round trip mismatch:\n got %+v\nwant %+v", out, in)
	}
}

// TestSaveStoppedTasksAtomicNoTempLeftovers: the atomic write renames its temp
// file over the target and leaves nothing behind in the directory, and the
// batch reads back intact through loadStoppedTasks.
func TestSaveStoppedTasksAtomicNoTempLeftovers(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stopped-tasks.json")
	in := []task{queueTask("fraq/demo#8", "fraq", "demo", 8), queueTask("fraq/other#9", "fraq", "other", 9)}
	if err := saveStoppedTasks(path, in); err != nil {
		t.Fatalf("save stopped tasks: %v", err)
	}
	leftovers, err := filepath.Glob(filepath.Join(dir, ".stopped-tasks-*.json"))
	if err != nil {
		t.Fatalf("glob temp files: %v", err)
	}
	if len(leftovers) != 0 {
		t.Errorf("temp files left behind: %v", leftovers)
	}
	got, err := loadStoppedTasks(path)
	if err != nil {
		t.Fatalf("load stopped tasks: %v", err)
	}
	if !reflect.DeepEqual(got, in) {
		t.Errorf("round trip mismatch:\n got %+v\nwant %+v", got, in)
	}
}

// TestQueueResumePreservesRevisionPriority asserts airesume re-enqueues tasks
// into their original lane (isRevision round-trips through the stopped file),
// so a resumed revision still runs before new tasks queued afterwards.
func TestQueueResumePreservesRevisionPriority(t *testing.T) {
	o := newQueueCtlTestOrchestrator(t)
	o.cfg.MaxConcurrentTasks = 1

	rev := queueTask("fraq/demo#4", "fraq", "demo", 4) // queueTask: isRevision true
	newTask := rev
	newTask.key = "fraq/demo#3"
	newTask.isRevision = false
	if err := saveStoppedTasks(o.cfg.StoppedTasksFile, []task{newTask, rev}); err != nil {
		t.Fatalf("seed stopped file: %v", err)
	}

	if rec := callQueueResume(o); rec.Code != http.StatusOK {
		t.Fatalf("queue resume: got %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
	// A fresh new task arrives while the resumed ones are queued.
	if code := postIssue(t, o, "fraq", "demo", 6, false); code != http.StatusAccepted {
		t.Fatalf("issue #6: got %d, want 202", code)
	}

	order := make(chan string, 3)
	o.processTask = func(tk task) taskOutcome {
		order <- tk.key
		return outcomeNone
	}
	cancel := startWorker(o)
	defer func() {
		cancel()
		o.workersWg.Wait()
	}()

	want := []string{"fraq/demo#4", "fraq/demo#3", "fraq/demo#6"}
	got := make([]string, 0, len(want))
	for len(got) < len(want) {
		select {
		case k := <-order:
			got = append(got, k)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for tasks; got %v, want %v", got, want)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("resume priority order = %v, want %v", got, want)
	}
}
