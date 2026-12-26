package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// gitRun runs a git command in repo and fails the test on error, returning the
// trimmed combined output.
func gitRun(t *testing.T, repo string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = repo
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeGitFile(t *testing.T, repo, path, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, path), []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// newGitRepo initialises a fresh repository with a single base commit whose
// file.txt contains "base content". It returns the repo path, the base commit
// SHA and a reset function that restores HEAD and the working tree to base.
func newGitRepo(t *testing.T) (repo, baseCommit, baseTree string, reset func()) {
	t.Helper()
	repo = t.TempDir()
	gitRun(t, repo, "init", "-q")
	gitRun(t, repo, "config", "user.name", "tester")
	gitRun(t, repo, "config", "user.email", "tester@example.com")
	gitRun(t, repo, "config", "commit.gpgsign", "false")
	writeGitFile(t, repo, "file.txt", "base content\n")
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-q", "-m", "base")
	baseCommit = gitRun(t, repo, "rev-parse", "HEAD")
	baseTree = gitRun(t, repo, "rev-parse", "HEAD^{tree}")
	reset = func() { gitRun(t, repo, "reset", "--hard", baseCommit) }
	return repo, baseCommit, baseTree, reset
}

// TestResolveCoderResult proves the orchestrator decides changes by repository
// tree content, not by whether HEAD moved. It runs against a real temporary
// repository and covers the cases that used to be no-ops triggering CI: an empty
// commit, a commit that reverts the tree back to the base, and a dirty tree
// restored to the base and committed, alongside real changes.
func TestResolveCoderResult(t *testing.T) {
	cfg := config{} // GiteaToken is unused for a local repository
	index := int64(42)
	ctx := t.Context()

	t.Run("no changes, clean tree -> false", func(t *testing.T) {
		repo, _, baseTree, reset := newGitRepo(t)
		defer reset()

		changed, headSHA, err := resolveCoderResult(ctx, cfg, repo, index, baseTree)
		if err != nil {
			t.Fatalf("resolveCoderResult: %v", err)
		}
		if changed {
			t.Error("unchanged tree must not be reported as a change")
		}
		if headSHA == "" {
			t.Error("headSHA must be populated")
		}
	})

	t.Run("empty commit -> false", func(t *testing.T) {
		repo, _, baseTree, reset := newGitRepo(t)
		defer reset()

		// The coder moves HEAD without touching the tree.
		gitRun(t, repo, "commit", "--allow-empty", "-m", "empty")

		changed, _, err := resolveCoderResult(ctx, cfg, repo, index, baseTree)
		if err != nil {
			t.Fatalf("resolveCoderResult: %v", err)
		}
		if changed {
			t.Error("an empty commit must not be reported as a change")
		}
	})

	t.Run("commit then revert working tree to base -> false", func(t *testing.T) {
		repo, _, baseTree, reset := newGitRepo(t)
		defer reset()

		// The coder commits a change, then reverts the file back to the base
		// content, leaving a dirty tree that, once committed, matches the base.
		writeGitFile(t, repo, "file.txt", "changed\n")
		gitRun(t, repo, "add", "-A")
		gitRun(t, repo, "commit", "-q", "-m", "change")
		writeGitFile(t, repo, "file.txt", "base content\n")

		changed, _, err := resolveCoderResult(ctx, cfg, repo, index, baseTree)
		if err != nil {
			t.Fatalf("resolveCoderResult: %v", err)
		}
		if changed {
			t.Error("a commit whose net tree matches the base must not be a change")
		}
	})

	t.Run("dirty real change -> true", func(t *testing.T) {
		repo, _, baseTree, reset := newGitRepo(t)
		defer reset()

		writeGitFile(t, repo, "file.txt", "changed\n")

		changed, _, err := resolveCoderResult(ctx, cfg, repo, index, baseTree)
		if err != nil {
			t.Fatalf("resolveCoderResult: %v", err)
		}
		if !changed {
			t.Error("a real change must be reported as a change")
		}
	})

	t.Run("untracked-only new file -> true, commits and cleans tree", func(t *testing.T) {
		repo, baseCommit, baseTree, reset := newGitRepo(t)
		defer reset()

		// The coder created a brand-new file and never staged it, so the index
		// and HEAD are untouched. resolveCoderResult must detect the change,
		// stage and commit it, move HEAD off the base, and leave a clean tree.
		writeGitFile(t, repo, "new-feature.go", "package main\n")

		changed, headSHA, err := resolveCoderResult(ctx, cfg, repo, index, baseTree)
		if err != nil {
			t.Fatalf("resolveCoderResult: %v", err)
		}
		if !changed {
			t.Error("an untracked new file must be reported as a change")
		}
		if headSHA == "" {
			t.Error("headSHA must be populated")
		}
		if got := gitRun(t, repo, "rev-parse", "HEAD"); got == baseCommit {
			t.Error("HEAD must have moved from the base commit after resolution")
		}
		if status := gitRun(t, repo, "status", "--porcelain"); strings.TrimSpace(status) != "" {
			t.Errorf("tree must be clean after resolution, got:\n%s", status)
		}
	})

	t.Run("clean tree with moved HEAD and real change -> true", func(t *testing.T) {
		repo, _, baseTree, reset := newGitRepo(t)
		defer reset()

		// The coder commits its own work and leaves a clean tree with a real change.
		writeGitFile(t, repo, "file.txt", "changed\n")
		gitRun(t, repo, "add", "-A")
		gitRun(t, repo, "commit", "-q", "-m", "change")

		changed, _, err := resolveCoderResult(ctx, cfg, repo, index, baseTree)
		if err != nil {
			t.Fatalf("resolveCoderResult: %v", err)
		}
		if !changed {
			t.Error("a clean tree whose HEAD moved to a new tree must be a change")
		}
	})
}

// TestStalledOnEarlierChanges proves that a coder iteration which produced no
// diff is not misreported as an ai-no-changes outcome when the branch already
// carries changes committed by earlier iterations. It compares the tree the
// task started from against the tree at the start of the current iteration.
func TestStalledOnEarlierChanges(t *testing.T) {
	t.Run("no commits after task start -> false", func(t *testing.T) {
		repo, _, initialTree, reset := newGitRepo(t)
		defer reset()

		// No commits yet, so the iteration base tree equals the initial tree: a
		// no-diff iteration here is a genuine ai-no-changes case, not stalled.
		iterationBaseTree := gitRun(t, repo, "rev-parse", "HEAD^{tree}")
		if iterationBaseTree != initialTree {
			t.Fatalf("iteration base tree %q != initial tree %q", iterationBaseTree, initialTree)
		}
		if stalledOnEarlierChanges(initialTree, iterationBaseTree) {
			t.Error("a no-diff iteration with no prior commits must not be stalled")
		}
	})

	t.Run("iteration 1 commits, iteration 2 no diff -> true", func(t *testing.T) {
		repo, _, initialTree, reset := newGitRepo(t)
		defer reset()

		// Iteration 1 commits a real change on the branch, moving it off the
		// initial tree. Iteration 2 starts from that changed tree and produces
		// no diff: the coder stalled on earlier changes.
		writeGitFile(t, repo, "file.txt", "changed\n")
		gitRun(t, repo, "add", "-A")
		gitRun(t, repo, "commit", "-q", "-m", "change")

		iterationBaseTree := gitRun(t, repo, "rev-parse", "HEAD^{tree}")
		if !stalledOnEarlierChanges(initialTree, iterationBaseTree) {
			t.Error("a no-diff iteration on top of committed changes must be stalled")
		}
	})

	t.Run("tree reverted exactly back to initial -> false", func(t *testing.T) {
		repo, _, initialTree, reset := newGitRepo(t)
		defer reset()

		// The branch carried changes, then was reverted so its tree matches the
		// initial tree exactly. Tree-content semantics mean the branch no longer
		// carries changes, so a no-diff iteration is not stalled.
		writeGitFile(t, repo, "file.txt", "changed\n")
		gitRun(t, repo, "add", "-A")
		gitRun(t, repo, "commit", "-q", "-m", "change")
		writeGitFile(t, repo, "file.txt", "base content\n")
		gitRun(t, repo, "add", "-A")
		gitRun(t, repo, "commit", "-q", "-m", "revert")

		iterationBaseTree := gitRun(t, repo, "rev-parse", "HEAD^{tree}")
		if iterationBaseTree != initialTree {
			t.Fatalf("reverted tree %q != initial tree %q", iterationBaseTree, initialTree)
		}
		if stalledOnEarlierChanges(initialTree, iterationBaseTree) {
			t.Error("a branch reverted to the initial tree must not be stalled")
		}
	})
}

// TestHasExplicitVerdict asserts the verdict-marker detection used to decide
// whether a reviewer retry is needed: explicit markers in any case are found,
// empty or cutoff text without a marker is not.
func TestHasExplicitVerdict(t *testing.T) {
	for _, tc := range []struct {
		name string
		out  string
		want bool
	}{
		{"approve", "APPROVE", true},
		{"approve lowercase", "verdict: approve", true},
		{"approve with nits", "APPROVE WITH NITS", true},
		{"request changes", "REQUEST CHANGES", true},
		{"request changes mixed case", "Verdict: request changes", true},
		{"embedded in prose", "The diff is clean. Verdict: APPROVE.", true},
		{"empty", "", false},
		{"whitespace", "   \n ", false},
		{"cutoff fragment", "I checked the error handling and the retry logic looks", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasExplicitVerdict(tc.out); got != tc.want {
				t.Errorf("hasExplicitVerdict(%q) = %v, want %v", tc.out, got, tc.want)
			}
		})
	}
}
