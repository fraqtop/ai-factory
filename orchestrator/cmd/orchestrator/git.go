package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// ---- workspace / git ----

// workspaceDir returns the deterministic workspace path for a task. It is the
// single source of truth for the <repo>-issue-<N> layout, so cleanup and
// preparation always agree on the directory.
func workspaceDir(workspacesDir, repo string, index int64) string {
	return filepath.Join(workspacesDir, fmt.Sprintf("%s-issue-%d", repo, index))
}

// removeWorkspace deletes a task's workspace directory if present. It is
// best-effort: a removal failure is only logged so it never fails the surrounding
// operation.
func removeWorkspace(cfg config, repo string, index int64) {
	wsDir := workspaceDir(cfg.WorkspacesDir, repo, index)
	// Defense-in-depth: never remove a path that escapes the workspaces dir, even
	// if repo contained a "/" or "..".
	if !withinWorkspaces(cfg.WorkspacesDir, wsDir) {
		slog.Warn("workspace cleanup skipped: path escapes workspaces dir", "repo", repo, "dir", wsDir)
		return
	}
	// Only log a successful cleanup when something actually existed; a missing
	// directory (e.g. a failure before prepareWorkspace) is reported at debug.
	if _, err := os.Stat(wsDir); os.IsNotExist(err) {
		slog.Debug("workspace cleanup skipped: dir absent", "dir", wsDir)
		return
	}
	if err := os.RemoveAll(wsDir); err != nil {
		slog.Warn("workspace cleanup failed", "dir", wsDir, "error", err)
		return
	}
	slog.Info("workspace cleaned up", "dir", wsDir)
}

// withinWorkspaces reports whether p, after cleaning, stays inside base. It
// guards RemoveAll against a repo value that would form an escaping path.
func withinWorkspaces(base, p string) bool {
	base = filepath.Clean(base)
	p = filepath.Clean(p)
	return p == base || strings.HasPrefix(p, base+string(os.PathSeparator))
}

// cloneRepoURL builds the authenticated clone URL for owner/repo from the
// orchestrator config, embedding the token in the URL authority so special
// characters are escaped. Reused by workspace preparation and by the
// background re-index.
func cloneRepoURL(cfg config, owner, repo string) (string, error) {
	u, err := url.Parse(cfg.GiteaURL)
	if err != nil {
		return "", fmt.Errorf("parse gitea url: %w", err)
	}
	scheme := u.Scheme
	if scheme == "" {
		scheme = "http"
	}
	uu := url.URL{
		Scheme: scheme,
		Host:   u.Host,
		Path:   "/" + owner + "/" + repo + ".git",
		User:   url.User(cfg.GiteaToken),
	}
	return uu.String(), nil
}

// bootstrapEmptyRepo gives a commit-less repository its first commit on main
// and pushes it, so origin/main exists for the task branch, merge, diff and PR
// steps that follow. A freshly created Gitea repo has no commits at all, which
// makes every origin/main reference below fail; this seeds one empty commit.
// It is a no-op when origin/main already resolves or when HEAD resolves at all
// (the repo has commits — leave it alone).
func bootstrapEmptyRepo(ctx context.Context, token, ws string) error {
	if _, err := runGit(ctx, token, ws, "rev-parse", "--verify", "origin/main"); err == nil {
		return nil
	}
	if _, err := runGit(ctx, token, ws, "rev-parse", "--verify", "HEAD"); err == nil {
		return nil // repo has commits; not the empty-repo case
	}
	if _, err := runGit(ctx, token, ws, "checkout", "-B", "main"); err != nil {
		return fmt.Errorf("bootstrap checkout main: %w", err)
	}
	if _, err := runGit(ctx, token, ws, "-c", "user.name="+identityName, "-c", "user.email="+identityEmail,
		"commit", "--allow-empty", "-m", "chore: bootstrap empty repository"); err != nil {
		return fmt.Errorf("bootstrap initial commit: %w", err)
	}
	if _, err := runGit(ctx, token, ws, "push", "-u", "origin", "main"); err != nil {
		return fmt.Errorf("bootstrap push main: %w", err)
	}
	slog.Info("bootstrapped empty repository with initial commit on main", "dir", ws)
	return nil
}

func prepareWorkspace(ctx context.Context, cfg config, owner, repo string, index int64, export exportTarget) (string, error) {
	ws := workspaceDir(cfg.WorkspacesDir, repo, index)
	branch := fmt.Sprintf("ai/issue-%d", index)

	cloneURL, err := cloneRepoURL(cfg, owner, repo)
	if err != nil {
		return "", err
	}

	if _, err := os.Stat(ws); os.IsNotExist(err) {
		if _, err := runGit(ctx, cfg.GiteaToken, cfg.WorkspacesDir, "clone", cloneURL, ws); err != nil {
			return "", fmt.Errorf("clone: %w", err)
		}
	} else {
		// Resume (e.g. after a human pause): fetch only — never reset --hard,
		// which would wipe the commits accumulated on the task branch.
		// Drop a stale index.lock first: a git process killed by a pause signal
		// can leave it behind and make every subsequent git command fail.
		_ = os.Remove(filepath.Join(ws, ".git", "index.lock"))
		if _, err := runGit(ctx, cfg.GiteaToken, ws, "fetch", "--prune", "origin"); err != nil {
			return "", fmt.Errorf("fetch: %w", err)
		}
	}

	// Empty-repo bootstrap: a freshly created Gitea repo has no commits, so
	// origin/main does not exist and every step below (task branch from
	// origin/main, merge, PR base) would fail. Seed one initial commit first.
	if err := bootstrapEmptyRepo(ctx, cfg.GiteaToken, ws); err != nil {
		return "", fmt.Errorf("bootstrap empty repo: %w", err)
	}

	// Upstream PR delivery (issue #16): fetch the upstream base into
	// refs/remotes/upstream/<base> (strictly, never --force) and mirror it
	// ff-only onto Gitea main (a rejected push warns and leaves main untouched).
	// A divergence warns and the task continues on the local main, so a broken
	// upstream never blocks the pipeline.
	upstreamSynced := false
	if export.mode == exportPR && strings.TrimSpace(export.settings.URL) != "" {
		upstreamSynced = syncUpstreamBaseBranch(ctx, cfg, owner, repo, ws, export.settings)
	}

	// Check out the task branch without losing its accumulated commits: prefer
	// the remote state (origin/<branch>), fall back to a local-only branch, and
	// create it fresh from origin/main when neither exists.
	hasRemoteBranch := true
	if _, err := runGit(ctx, cfg.GiteaToken, ws, "rev-parse", "--verify", "origin/"+branch); err != nil {
		hasRemoteBranch = false
	}
	hasLocalBranch := true
	if _, err := runGit(ctx, cfg.GiteaToken, ws, "rev-parse", "--verify", branch); err != nil {
		hasLocalBranch = false
	}

	// The merge base for the task branch: the synced upstream tip in pr mode
	// (never the local origin/main, which may have diverged from upstream),
	// otherwise origin/main as before.
	baseRef := "origin/main"
	if upstreamSynced {
		baseRef = "refs/remotes/upstream/" + export.settings.baseBranch()
	}

	switch {
	case hasRemoteBranch:
		if _, err := runGit(ctx, cfg.GiteaToken, ws, "checkout", "-B", branch, "origin/"+branch); err != nil {
			return "", fmt.Errorf("checkout task branch from origin: %w", err)
		}
	case hasLocalBranch:
		if _, err := runGit(ctx, cfg.GiteaToken, ws, "checkout", branch); err != nil {
			return "", fmt.Errorf("checkout task branch: %w", err)
		}
	default:
		// A fresh task branch is seeded straight at baseRef; nothing to merge.
		if _, err := runGit(ctx, cfg.GiteaToken, ws, "checkout", "-B", branch, baseRef); err != nil {
			return "", fmt.Errorf("create task branch from %s: %w", baseRef, err)
		}
	}

	// Merge the freshly fetched base into an existing task branch so resumed
	// work builds on the latest base. A just-created branch already sits at
	// baseRef — merging into itself is pointless, so skip it. On a merge
	// conflict, abort and recreate the branch cleanly from baseRef (accumulated
	// branch progress is lost — warn).
	if hasRemoteBranch || hasLocalBranch {
		if _, err := runGit(ctx, cfg.GiteaToken, ws, "merge", "--no-edit", baseRef); err != nil {
			slog.Warn("merge into task branch failed; recreating branch from base", "branch", branch, "base", baseRef, "error", err)
			if _, aerr := runGit(ctx, cfg.GiteaToken, ws, "merge", "--abort"); aerr != nil {
				slog.Warn("git merge --abort failed", "error", aerr)
			}
			if _, err := runGit(ctx, cfg.GiteaToken, ws, "checkout", "-B", branch, baseRef); err != nil {
				return "", fmt.Errorf("recreate task branch from %s: %w", baseRef, err)
			}
		}
	}
	if _, err := runGit(ctx, cfg.GiteaToken, ws, "config", "user.name", identityName); err != nil {
		return "", fmt.Errorf("git config user.name: %w", err)
	}
	if _, err := runGit(ctx, cfg.GiteaToken, ws, "config", "user.email", identityEmail); err != nil {
		return "", fmt.Errorf("git config user.email: %w", err)
	}
	if err := ensureLocalExcludes(ctx, cfg.GiteaToken, ws, repo); err != nil {
		return "", fmt.Errorf("local excludes: %w", err)
	}
	return ws, nil
}

// ensureLocalExcludes adds local-only git excludes so build artifacts never show
// up in `git status` or `git add -A`. It writes to .git/info/exclude and never
// touches the repository's tracked .gitignore.
func ensureLocalExcludes(ctx context.Context, token, ws, repo string) error {
	p, err := runGit(ctx, token, ws, "rev-parse", "--git-path", "info/exclude")
	if err != nil {
		return fmt.Errorf("resolve exclude path: %w", err)
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(ws, p)
	}

	var existing string
	if data, err := os.ReadFile(p); err == nil {
		existing = string(data)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("read exclude file: %w", err)
	}

	patterns := []string{
		"/" + repo,
		"*.test",
		"*.out",
		"*.exe",
		"bin/",
		"dist/",
		"coverage.out",
		"coverage.html",
	}
	updated := appendMissingLines(existing, patterns)
	if updated == existing {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return fmt.Errorf("create exclude directory: %w", err)
	}
	if err := os.WriteFile(p, []byte(updated), 0o644); err != nil {
		return fmt.Errorf("write exclude file: %w", err)
	}
	return nil
}

// appendMissingLines appends lines that are not already present (ignoring
// surrounding whitespace on each line), preserving existing content/comments.
func appendMissingLines(existing string, lines []string) string {
	seen := make(map[string]bool)
	for _, line := range strings.Split(existing, "\n") {
		seen[strings.TrimSpace(line)] = true
	}
	var b strings.Builder
	b.WriteString(existing)
	if existing != "" && !strings.HasSuffix(existing, "\n") {
		b.WriteString("\n")
	}
	for _, line := range lines {
		if !seen[strings.TrimSpace(line)] {
			b.WriteString(line)
			b.WriteString("\n")
		}
	}
	return b.String()
}

// runGit runs a git command in dir and returns its trimmed stdout. The token is
// used only to mask secrets from the returned error, which may surface git's own
// stderr (which includes the credential-bearing URL on auth failures).
func runGit(ctx context.Context, token, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	if err := cmd.Run(); err != nil {
		// exec reports a context-cancelled kill as "signal: killed"; when the
		// kill came from cancellation (a human paused the task via ai-paused),
		// surface context.Canceled so callers can tell a pause apart from a
		// genuine git failure.
		if cerr := ctx.Err(); errors.Is(cerr, context.Canceled) {
			err = cerr
		}
		return strings.TrimSpace(out.String()), fmt.Errorf("git %s: %w: %s",
			maskSecret(strings.Join(args, " "), token), err, maskSecret(strings.TrimSpace(errOut.String()), token))
	}
	return strings.TrimSpace(out.String()), nil
}

// maskSecret replaces the Gitea token in s with "***" so it never reaches logs.
func maskSecret(s, token string) string {
	if token == "" {
		return s
	}
	return strings.ReplaceAll(s, token, "***")
}

// syncBranchWithMain fetches origin and, when baseRef carries commits that
// HEAD does not have, rebases the current branch onto it. baseRef selects the
// base ("origin/main" by default; pr mode passes the synced upstream tip, e.g.
// refs/remotes/upstream/main). It reports whether a rebase happened and — when
// the rebase stopped on conflicts — the conflicting files, with the rebase state
// cleanly aborted so the workspace stays usable. A rebase failure that is not a
// conflict (e.g. a dirty tree) is returned as err; behind==0 short-circuits
// without touching the branch.
func syncBranchWithMain(ctx context.Context, token, ws, branch, baseRef string) (rebased bool, conflictFiles []string, err error) {
	if strings.TrimSpace(baseRef) == "" {
		baseRef = "origin/main"
	}
	// Safety abort: a previous iteration may have left an unfinished
	// merge --no-commit (MERGE_HEAD) in the workspace for the coder to resolve;
	// git rebase refuses to run while MERGE_HEAD exists. The error is ignored
	// when no merge is in progress.
	_, _ = runGit(ctx, token, ws, "merge", "--abort")
	if _, ferr := runGit(ctx, token, ws, "fetch", "--prune", "origin"); ferr != nil {
		return false, nil, fmt.Errorf("git fetch: %w", ferr)
	}
	behindStr, err := runGit(ctx, token, ws, "rev-list", "--count", "HEAD.."+baseRef)
	if err != nil {
		return false, nil, fmt.Errorf("git rev-list HEAD..%s: %w", baseRef, err)
	}
	if strings.TrimSpace(behindStr) == "0" {
		return false, nil, nil
	}
	if _, rebaseErr := runGit(ctx, token, ws, "rebase", baseRef); rebaseErr != nil {
		unmerged, _ := runGit(ctx, token, ws, "diff", "--name-only", "--diff-filter=U")
		for line := range strings.SplitSeq(unmerged, "\n") {
			if f := strings.TrimSpace(line); f != "" {
				conflictFiles = append(conflictFiles, f)
			}
		}
		if _, aerr := runGit(ctx, token, ws, "rebase", "--abort"); aerr != nil {
			slog.Warn("git rebase --abort failed", "branch", branch, "error", aerr)
		}
		if len(conflictFiles) > 0 {
			return false, conflictFiles, nil
		}
		return false, nil, rebaseErr
	}
	return true, nil, nil
}

// resolveCoderResult inspects the working tree after a coder run and reports
// whether the coder changed the repository. It commits any uncommitted changes
// (the orchestrator owns that commit), resolves the resulting HEAD tree and HEAD
// commit, and compares the tree against `baseTree` (captured before the coder
// run). It returns whether the trees differ and the current HEAD commit SHA for
// CI polling.
//
// The decision is on tree content, so an empty commit — or a commit that reverts
// the tree back to the base — leaves the trees equal and reports false, which
// keeps the orchestrator from pushing and starting a no-op CI run.
func resolveCoderResult(ctx context.Context, cfg config, ws string, index int64, baseTree string) (changed bool, headSHA string, err error) {
	status, err := runGit(ctx, cfg.GiteaToken, ws, "status", "--porcelain")
	if err != nil {
		return false, "", fmt.Errorf("git status: %w", err)
	}
	if strings.TrimSpace(status) != "" {
		// Dirty tree: the coder left uncommitted changes. Stage, commit and take
		// ownership of the commit.
		if _, err := runGit(ctx, cfg.GiteaToken, ws, "add", "-A"); err != nil {
			return false, "", fmt.Errorf("git add: %w", err)
		}
		// Best-effort commit subject from the cloud fast role; fall back to the
		// generic message when the gateway is down or the diff is empty.
		diff, _ := runGit(ctx, cfg.GiteaToken, ws, "diff", "--cached")
		msg := generateCommitMessage(ctx, cfg.LLMGatewayURL, index, diff)
		if _, err := runGit(ctx, cfg.GiteaToken, ws, "commit", "-m", msg); err != nil {
			return false, "", fmt.Errorf("git commit: %w", err)
		}
	}

	afterTree, err := runGit(ctx, cfg.GiteaToken, ws, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return false, "", fmt.Errorf("git rev-parse HEAD^{tree} (after coder): %w", err)
	}
	headSHA, err = runGit(ctx, cfg.GiteaToken, ws, "rev-parse", "HEAD")
	if err != nil {
		return false, "", fmt.Errorf("git rev-parse HEAD (after coder): %w", err)
	}
	return coderProducedChanges(baseTree, afterTree), headSHA, nil
}

// coderProducedChanges reports whether the repository tree changed between two
// commits. It returns true when `afterTree` differs from `beforeTree`. The
// comparison is on tree content (the output of `git rev-parse HEAD^{tree}`), so a
// move of HEAD that leaves the tree identical to the base — an empty commit or a
// commit that reverts the tree back to the base — counts as no change. This is the
// orchestrator's guard against pushing (and starting CI for) a no-op.
func coderProducedChanges(beforeTree, afterTree string) bool {
	return strings.TrimSpace(beforeTree) != strings.TrimSpace(afterTree)
}

// stalledOnEarlierChanges reports whether a coder iteration that produced no
// diff is merely stalled on top of changes committed by earlier iterations.
// When the branch already differs from the tree the task started from, a
// no-diff iteration means the coder did not address the CI/review feedback;
// it must not be reported as an ai-no-changes outcome.
func stalledOnEarlierChanges(initialTree, iterationBaseTree string) bool {
	return coderProducedChanges(initialTree, iterationBaseTree)
}
