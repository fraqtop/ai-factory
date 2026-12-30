package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	codegitea "code.gitea.io/sdk/gitea"
)

// ---- upstream delivery (issue #16) ----
//
// The upstreams file maps "owner/repo" keys to a remote repository the
// completed work must be delivered to (GitHub or GitLab). It is hot-reloaded
// before every webhook lookup, so editing the file takes effect without a
// restart. Per-issue delivery labels override the repository default:
// ai-local-only never delivers, ai-push-main pushes a single squash commit
// onto the upstream base branch, ai-upstream-pr opens (or reuses) an upstream
// pull/merge request from an export branch.

// Export modes: where the completed work lands.
const (
	exportNone     = "none"
	exportPushMain = "push_main"
	exportPR       = "pr"
)

// upstreamRepoSettings is one entry of upstreams.json.
type upstreamRepoSettings struct {
	Provider      string `json:"provider"` // github | gitlab
	URL           string `json:"url"`      // git clone URL
	APIBase       string `json:"api_base"` // REST API base (default per provider)
	Project       string `json:"project"`  // GitLab project path (default owner/repo)
	BaseBranch    string `json:"base_branch"`
	TokenEnv      string `json:"token_env"` // env var holding the API/git token
	DefaultExport string `json:"default_export"`
	// ImportAssigned opts this repo into the background import of its open
	// external issues assigned to the token owner into local Gitea. Off unless
	// explicitly set to true in upstreams.json (hot-reloaded, no restart).
	ImportAssigned bool `json:"import_assigned"`
}

// token reads the API token from the environment variable named by TokenEnv.
func (s upstreamRepoSettings) token() string {
	if strings.TrimSpace(s.TokenEnv) == "" {
		return ""
	}
	return os.Getenv(s.TokenEnv)
}

// baseBranch returns the configured base branch, defaulting to main.
func (s upstreamRepoSettings) baseBranch() string {
	return cmp.Or(s.BaseBranch, "main")
}

// gitURL returns the clone URL with the token embedded in the authority (so
// git authenticates over HTTPS). Only http(s) URLs are rewritten: tokens are
// never injected into file:// or bare local-path URLs.
func (s upstreamRepoSettings) gitURL(token string) string {
	if strings.TrimSpace(s.URL) == "" || strings.TrimSpace(token) == "" {
		return s.URL
	}
	u, err := url.Parse(s.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return s.URL
	}
	uu := url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, User: url.User(token)}
	return uu.String()
}

// apiBase returns the REST API base: the configured api_base, or the provider
// default (GitHub api.github.com, GitLab gitlab.com/api/v4).
func (s upstreamRepoSettings) apiBase() string {
	if base := strings.TrimRight(strings.TrimSpace(s.APIBase), "/"); base != "" {
		return base
	}
	if s.Provider == "gitlab" {
		return "https://gitlab.com/api/v4"
	}
	return "https://api.github.com"
}

// exportTarget is the delivery decision for one task: the resolved mode plus
// the upstream settings of its repo (zero value = no delivery configured).
type exportTarget struct {
	mode     string
	settings upstreamRepoSettings
}

// delivers reports whether this task has an actual remote to deliver to.
func (e exportTarget) delivers() bool {
	return e.mode != exportNone && strings.TrimSpace(e.settings.URL) != ""
}

// resolveExportMode applies the delivery-label precedence: ai-local-only
// (none) wins over everything, then ai-upstream-pr (pr), then ai-push-main
// (push_main); with no label the repository default applies, falling back to
// none for repos without an upstreams.json entry.
func resolveExportMode(repoDefault string, hasLocalOnly, hasPushMain, hasUpstreamPR bool) string {
	switch {
	case hasLocalOnly:
		return exportNone
	case hasUpstreamPR:
		return exportPR
	case hasPushMain:
		return exportPushMain
	case repoDefault != "":
		return repoDefault
	default:
		return exportNone
	}
}

// resolveTaskExport hot-reloads the upstreams file for the "owner/repo" key
// and resolves the task's delivery mode from its labels and the repo default.
// A missing file or missing entry resolves to no delivery: repos without an
// entry behave exactly as before this feature.
func resolveTaskExport(file, repoKey string, hasLocalOnly, hasPushMain, hasUpstreamPR bool) exportTarget {
	repos, err := loadUpstreamReposFile(file)
	if err != nil {
		slog.Warn("upstreams file ignored", "error", err)
	}
	settings, _ := repos[repoKey]
	return exportTarget{
		mode:     resolveExportMode(settings.DefaultExport, hasLocalOnly, hasPushMain, hasUpstreamPR),
		settings: settings,
	}
}

// refreshTaskExport re-resolves the task's delivery mode from the issue's live
// labels: two label clicks arrive as separate webhooks, so the export captured
// at queue time can be stale (ai-upstream-pr added right after the trigger),
// and a delivery-label change while the task runs must take effect too. A
// failed fetch is fail-open: log and keep the fallback so the pipeline never
// dies on a Gitea hiccup.
func (o *orchestrator) refreshTaskExport(client *codegitea.Client, owner, repo string, index int64, fallback exportTarget) exportTarget {
	issue, _, err := client.GetIssue(owner, repo, index)
	if err != nil {
		slog.Warn("refresh task export: fetch issue", "owner", owner, "repo", repo, "issue", index, "error", err)
		return fallback
	}
	hasLocalOnly, hasPushMain, hasUpstreamPR := false, false, false
	for _, l := range issue.Labels {
		switch l.Name {
		case labelAILocalOnly:
			hasLocalOnly = true
		case labelAIPushMain:
			hasPushMain = true
		case labelAIUpstreamPR:
			hasUpstreamPR = true
		}
	}
	return resolveTaskExport(o.cfg.UpstreamsFile, owner+"/"+repo, hasLocalOnly, hasPushMain, hasUpstreamPR)
}

// deliverReadyPRToUpstream performs the deferred upstream delivery (issue #49):
// a human reviewed the local ai/issue-N PR and clicked ai-upstream-pr on it (or
// on its source issue), so the existing branch goes to the external repository
// right away — no agent/CI re-run. An issue-level ai-local-only still wins (the
// explicit ban blocks delivery; the human removes the label themselves), while
// ai-local-only on the PR itself is ignored — the click IS the approval. The
// export is resolved with hasUpstreamPR=true so the click overrides the repo
// default ("none" in the deferred scenario). A temporary workspace is prepared
// by prepareWorkspace (it pulls the pushed ai/issue-N branch and syncs
// refs/remotes/upstream/<base>) and always removed; delivery itself runs through
// deliverUpstreamAndNotify (single squash commit over the fresh upstream base,
// clean buildUpstreamPRBody, export/issue-<N> branch, issue comment + Telegram).
// ai-upstream-pr is deliberately left in place: runUpstreamPRSync keeps
// tracking the external PR/MR afterwards. prIndex is logging-only. Failures are
// warn-only: the local task is complete and must never fail because of delivery.
func (o *orchestrator) deliverReadyPRToUpstream(ctx context.Context, owner, repo string, issueIndex, prIndex int64) {
	client, err := codegitea.NewClient(o.cfg.GiteaURL, codegitea.SetToken(o.cfg.GiteaToken),
		codegitea.SetHTTPClient(&http.Client{Timeout: dependencyCheckTimeout}))
	if err != nil {
		slog.Warn("deferred export: gitea client", "owner", owner, "repo", repo, "issue", issueIndex, "error", err)
		return
	}
	issue, _, err := client.GetIssue(owner, repo, issueIndex)
	if err != nil {
		slog.Warn("deferred export: fetch source issue", "owner", owner, "repo", repo, "issue", issueIndex, "error", err)
		return
	}
	for _, l := range issue.Labels {
		if l.Name == labelAILocalOnly {
			slog.Info("deferred export skipped: issue carries ai-local-only", "owner", owner, "repo", repo, "issue", issueIndex, "pr", prIndex)
			commentIssue(client, owner, repo, issueIndex, fmt.Sprintf(
				"⏭️ Доставка во внешний репозиторий пропущена: на исходной задаче стоит метка `%s`. Снимите её с задачи и перепоставьте `%s` на PR или на саму задачу, чтобы отправить ветку `%s`.",
				labelAILocalOnly, labelAIUpstreamPR, fmt.Sprintf("ai/issue-%d", issueIndex)))
			return
		}
	}
	target := resolveTaskExport(o.cfg.UpstreamsFile, owner+"/"+repo, false, false, true)
	if !target.delivers() || target.mode != exportPR {
		slog.Warn("deferred export skipped: repo has no PR delivery configured",
			"owner", owner, "repo", repo, "issue", issueIndex, "pr", prIndex, "mode", target.mode)
		commentIssue(client, owner, repo, issueIndex, fmt.Sprintf(
			"⚠️ Доставка во внешний репозиторий невозможна: для репозитория `%s/%s` не настроена PR-доставка — проверьте запись и поле `url` в `upstreams.json`.",
			owner, repo))
		return
	}
	ws, err := prepareWorkspace(ctx, o.cfg, owner, repo, issueIndex, target)
	if err != nil {
		slog.Warn("deferred export: prepare workspace", "owner", owner, "repo", repo, "issue", issueIndex, "pr", prIndex, "error", err)
		return
	}
	defer removeWorkspace(o.cfg, repo, issueIndex)

	// The branch must still exist on origin: prepareWorkspace silently seeds a
	// fresh ai/issue-N from the upstream base when it is gone, which would push
	// an empty PR nobody asked for. Tell the human instead.
	branch := fmt.Sprintf("ai/issue-%d", issueIndex)
	if _, err := runGit(ctx, o.cfg.GiteaToken, ws, "rev-parse", "--verify", "origin/"+branch); err != nil {
		slog.Warn("deferred export skipped: task branch missing on origin",
			"owner", owner, "repo", repo, "issue", issueIndex, "pr", prIndex, "branch", branch, "error", err)
		commentIssue(client, owner, repo, issueIndex, fmt.Sprintf(
			"⚠️ Доставка во внешний репозиторий невозможна: ветка `%s` не найдена в `origin` — она уже удалена, задача не доставлена.",
			branch))
		return
	}

	slog.Info("deferred export: delivering ready PR to upstream",
		"owner", owner, "repo", repo, "issue", issueIndex, "pr", prIndex, "branch", branch, "workspace", ws)
	pushed, failed := o.deliverUpstreamAndNotify(ctx, client, target, owner, repo, issueIndex,
		branch, issue.Title, issue.Body)
	if !pushed && !failed {
		// Issue #61: the upstream base already carries the work (an earlier
		// run pushed it): tell the human instead of leaving the click looking
		// ignored. A failed delivery has its own ⚠️ comment already posted.
		commentIssue(client, owner, repo, issueIndex, fmt.Sprintf(
			"ℹ️ Ветка апстрима (%s) уже содержит эти изменения — новый Pull Request не создавался.",
			target.settings.baseBranch()))
	}
}

// loadUpstreamReposFile reads the upstreams JSON file ({"owner/repo":{...}},
// partial fields allowed; base_branch defaults to "main", default_export to
// "none"). A missing file is inert (nil, nil); malformed JSON, entries with an
// unknown provider or broken entries are warned about and skipped so one bad
// entry never disables the whole file.
func loadUpstreamReposFile(path string) (map[string]upstreamRepoSettings, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var raw map[string]jsontext.Value
	if err := json.UnmarshalRead(strings.NewReader(string(data)), &raw); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	out := make(map[string]upstreamRepoSettings, len(raw))
	for key, val := range raw {
		var s upstreamRepoSettings
		if err := json.Unmarshal(val, &s); err != nil {
			slog.Warn("upstreams file: malformed entry, ignoring", "repo", key, "error", err)
			continue
		}
		// Case-insensitive matching before validation: "GitHub", "Push_Main"
		// and friends resolve to the same constants without warnings. The
		// default_export is normalized first: an omitted field means "none",
		// not "unknown".
		s.Provider = strings.ToLower(strings.TrimSpace(s.Provider))
		s.DefaultExport = cmp.Or(strings.ToLower(strings.TrimSpace(s.DefaultExport)), exportNone)
		if s.Provider != "github" && s.Provider != "gitlab" {
			slog.Warn("upstreams file: unknown provider, ignoring entry", "repo", key, "provider", s.Provider)
			continue
		}
		s.BaseBranch = cmp.Or(strings.TrimSpace(s.BaseBranch), "main")
		switch s.DefaultExport {
		case exportNone, exportPushMain, exportPR:
		default:
			slog.Warn("upstreams file: unknown default_export, using none", "repo", key, "default_export", s.DefaultExport)
			s.DefaultExport = exportNone
		}
		out[key] = s
	}
	return out, nil
}

// defaultUpstreamsFilePath is the default upstreams file location:
// ~/.local/share/ai-factory/upstreams.json.
func defaultUpstreamsFilePath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "share", "ai-factory", "upstreams.json")
}

// ---- git delivery ----

// upstreamDeliveryTimeout bounds the whole delivery (fetch, merge, push and
// the REST calls). runGit alone allows gitTimeout per command, so a hung remote
// would stall the pipeline far longer without an overall deadline. A package
// variable so tests can override it.
var upstreamDeliveryTimeout = 2 * time.Minute

// upstreamCleanupTimeout bounds the deferred workspace cleanup (reset --hard +
// checkout back to the task branch). It runs on a context detached from the
// delivery one, so an expired delivery deadline still leaves the workspace
// restored. A package variable so tests can override it.
var upstreamCleanupTimeout = 10 * time.Second

// syncUpstreamBaseBranch fetches the upstream base branch into its own
// refs/remotes/upstream/<base> ref — strictly, never with --force — and mirrors
// it fast-forward-only onto Gitea's refs/heads/main (a plain push, no --force
// or --force-with-lease) so a stale local main can never roll back fresh
// upstream edits. A rejected push (divergence, e.g. a manual commit on local
// main) warns and leaves Gitea main untouched; a divergent fetch warns and
// touches nothing. Returns true when refs/remotes/upstream/<base> is fresh and
// usable (fetch succeeded). Called from prepareWorkspace and the pre-finalize
// rebase step in pr mode, which seed the task branch / rebase onto the synced
// ref.
func syncUpstreamBaseBranch(ctx context.Context, cfg config, owner, repo, ws string, s upstreamRepoSettings) bool {
	token := s.token()
	base := s.baseBranch()
	ref := fmt.Sprintf("refs/heads/%s:refs/remotes/upstream/%s", base, base)
	if _, err := runGit(ctx, token, ws, "fetch", s.gitURL(token), ref); err != nil {
		slog.Warn("upstream base branch sync failed; continuing with local origin/main",
			"branch", base, "error", err)
		return false
	}
	upRef := "refs/remotes/upstream/" + base
	originRef := "refs/remotes/origin/main"
	// Local rev-parse calls: mask with cfg.GiteaToken like the push/update-ref
	// below, never with the upstream token.
	upSHA, err1 := runGit(ctx, cfg.GiteaToken, ws, "rev-parse", upRef)
	originSHA, err2 := runGit(ctx, cfg.GiteaToken, ws, "rev-parse", originRef)
	if err1 == nil && err2 == nil && strings.TrimSpace(upSHA) == strings.TrimSpace(originSHA) {
		return true // Gitea main already sits at the upstream tip: nothing to push
	}
	giteaURL, err := cloneRepoURL(cfg, owner, repo)
	if err != nil {
		slog.Warn("upstream base mirror: build Gitea clone URL", "error", err)
		return true
	}
	// Fast-forward-only push: a rejection (non-ff, e.g. a manual commit on local
	// main) leaves Gitea main untouched — refs/remotes/upstream/<base> is already
	// fresh either way, so the sync itself succeeded. giteaURL carries
	// cfg.GiteaToken in its authority, so runGit gets that token to mask: with
	// the upstream token the clone URL would leak into the error and this warning.
	if _, err := runGit(ctx, cfg.GiteaToken, ws, "push", giteaURL, upRef+":refs/heads/main"); err != nil {
		slog.Warn("upstream base mirror push rejected (not a fast-forward); Gitea main left untouched",
			"owner", owner, "repo", repo, "branch", base, "error", err)
		return true
	}
	// Keep the workspace's origin/main tracking ref at the mirrored tip so
	// indexWorkspaceIfNeeded and collectReviewDiff rely on the fresh base right
	// away. update-ref is safe with HEAD on the task branch. Local Gitea-side
	// operation: mask with cfg.GiteaToken like the push above.
	if _, err := runGit(ctx, cfg.GiteaToken, ws, "update-ref", originRef, upRef); err != nil {
		slog.Warn("upstream base mirror: update origin/main tracking ref", "error", err)
	}
	slog.Info("mirrored upstream base branch onto Gitea main (fast-forward)",
		"owner", owner, "repo", repo, "branch", base)
	return true
}

// deliverToUpstream pushes the task branch to the configured remote repo as a
// single squash commit ("feat: <title> (#<N>)", or the optional subject override
// suffixed with "(#<N>)"). push_main pushes it straight onto the upstream base
// branch; pr pushes an export/issue-<N> branch and opens (or reuses) an upstream
// pull/merge request, returning its web link. issueBody is the RAW source issue
// text: the export branch and number derive from it exactly like syncOneUpstreamPR
// (directive lines must survive here), while the PR/MR body sent to the API is the
// cleaned buildUpstreamPRBody output. pushed is true when something was delivered;
// (false, nil) means the upstream base already carried the work and there was
// nothing to push. The workspace is left on the task branch. Errors are reported
// to the caller, which comments and warns without failing the task.
func (o *orchestrator) deliverToUpstream(ctx context.Context, export exportTarget, owner, repo string, index int64, branch, title, issueBody string, subject ...string) (link string, pushed bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, upstreamDeliveryTimeout)
	defer cancel()
	s := export.settings
	ws := workspaceDir(o.cfg.WorkspacesDir, repo, index)
	token := s.token()
	cloneURL := s.gitURL(token)
	base := s.baseBranch()
	// The export branch and the commit reference the external issue number when
	// one is explicitly mentioned, else the Gitea index — computed from the raw
	// issue body so a directive-line reference (e.g. "Closes https://…/issues/1")
	// is never cut before the lookup. The ai/ prefix is Gitea-internal and never
	// leaks upstream.
	num := upstreamIssueNumber(extractExternalIssueNumber(title, issueBody), index)
	exportBranch := upstreamExportBranch(title, issueBody, index)
	msg := fmt.Sprintf("feat: %s (#%s)", title, num)
	// Optional Conventional Commit subject from finalize: keep it verbatim,
	// appending "(#<N>)" only when it does not already carry the reference.
	if len(subject) > 0 {
		if subj := strings.TrimSpace(subject[0]); subj != "" {
			msg = subj
			if !strings.HasSuffix(msg, fmt.Sprintf("(#%s)", num)) {
				msg = msg + fmt.Sprintf(" (#%s)", num)
			}
		}
	}

	// Fresh base from the upstream, then the export branch off it. The local
	// origin/main (Gitea) is never merged into or modified here.
	if _, err := runGit(ctx, token, ws, "fetch", cloneURL, fmt.Sprintf("refs/heads/%s", base)); err != nil {
		return "", false, fmt.Errorf("fetch upstream %s: %w", base, err)
	}
	// Files the task branch changed relative to its merge base with the fresh
	// upstream tip. The squash below must stage nothing else: when the local
	// base is stale and upstream moved on, the three-way merge can drag
	// unrelated content into the index. Both this diff and the staged one
	// below run with --no-renames so a rename inside the task branch keeps
	// both its old and new path in the allowed set, matching the raw paths
	// the staged diff reports.
	mbOut, err := runGit(ctx, token, ws, "merge-base", "FETCH_HEAD", branch)
	if err != nil {
		return "", false, fmt.Errorf("merge-base %s against upstream tip: %w", branch, err)
	}
	// git merge-base prints one SHA; take the first non-empty line so stray
	// blank lines never corrupt the <mergeBase>..branch range.
	mergeBase := ""
	for line := range strings.SplitSeq(mbOut, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			mergeBase = line
			break
		}
	}
	// An empty merge-base would silently widen the diff to "..<branch>" (the
	// whole repo history) instead of the task-branch changes — refuse it.
	if mergeBase == "" {
		return "", false, fmt.Errorf("merge-base %s against upstream tip: empty result", branch)
	}
	branchFiles, err := runGit(ctx, token, ws, "diff", "--no-renames", "--name-only", mergeBase+".."+branch)
	if err != nil {
		return "", false, fmt.Errorf("list task branch changes: %w", err)
	}
	allowed := make(map[string]bool)
	for _, f := range strings.Split(branchFiles, "\n") {
		if f = strings.TrimSpace(f); f != "" {
			allowed[f] = true
		}
	}
	if _, err := runGit(ctx, token, ws, "checkout", "-B", exportBranch, "FETCH_HEAD"); err != nil {
		_, _ = runGit(ctx, token, ws, "checkout", branch)
		return "", false, fmt.Errorf("checkout %s: %w", exportBranch, err)
	}
	// From here on the workspace sits on the export branch: restore the task
	// branch on every exit (success, error, or panic) exactly once, so no path
	// can leave the pipeline workspace stranded on the export branch. The
	// cleanup runs on a fresh short-lived context detached from the delivery
	// one — an expired delivery deadline must not break reset/checkout — and
	// resets first so a staged squash result (e.g. after a failed commit) can
	// never block the checkout back to the task branch.
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), upstreamCleanupTimeout)
		defer cancel()
		_, _ = runGit(cleanupCtx, token, ws, "reset", "--hard")
		_, _ = runGit(cleanupCtx, token, ws, "checkout", branch)
	}()
	if _, err := runGit(ctx, token, ws, "merge", "--squash", branch); err != nil {
		_, _ = runGit(ctx, token, ws, "merge", "--abort")
		return "", false, fmt.Errorf("merge --squash %s: %w", branch, err)
	}
	// Upstream already carries this content: nothing to deliver.
	if _, err := runGit(ctx, token, ws, "diff", "--cached", "--quiet"); err == nil {
		slog.Warn("upstream base already contains the work; nothing to deliver",
			"owner", owner, "repo", repo, "issue", index)
		return "", false, nil
	}
	// Safety net: only files the task branch itself changed may ride the squash
	// commit. A staged file outside that set means the merge dragged in
	// unrelated upstream content — refuse to deliver it; the deferred cleanup
	// (reset --hard + checkout) restores the task branch cleanly.
	stagedOut, err := runGit(ctx, token, ws, "diff", "--cached", "--no-renames", "--name-only")
	if err != nil {
		return "", false, fmt.Errorf("list staged files: %w", err)
	}
	var foreign []string
	for _, f := range strings.Split(stagedOut, "\n") {
		if f = strings.TrimSpace(f); f != "" && !allowed[f] {
			foreign = append(foreign, f)
		}
	}
	if len(foreign) > 0 {
		slog.Warn("squash staged files outside the task branch changes; refusing delivery",
			"owner", owner, "repo", repo, "issue", index, "files", foreign)
		return "", false, fmt.Errorf("squash staged files outside the task branch changes: %s", strings.Join(foreign, ", "))
	}
	// Explicit identity: the squash commit must not depend on any
	// pre-recorded user.name/user.email in the workspace's .git/config.
	if _, err := runGit(ctx, token, ws, "-c", "user.name="+identityName, "-c", "user.email="+identityEmail,
		"commit", "-m", msg); err != nil {
		return "", false, fmt.Errorf("commit export: %w", err)
	}

	if export.mode == exportPushMain {
		// Straight onto the base branch: a plain push is the fast-forward the
		// upstream must accept; a concurrent upstream update fails it safely.
		if _, err := runGit(ctx, token, ws, "push", cloneURL, "HEAD:refs/heads/"+base); err != nil {
			return "", false, fmt.Errorf("push upstream %s: %w", base, err)
		}
		slog.Info("upstream delivery complete (push_main)", "owner", owner, "repo", repo, "issue", index, "branch", base)
		return "", true, nil
	}

	// pr mode: force-with-lease onto the export branch (against its current
	// remote tip, when it exists), then open or reuse the pull/merge request.
	// The lease pins the full ref: a short ref could be ambiguous against other
	// refs of the same name (e.g. a tag).
	lease := "--force-with-lease"
	out, err := runGit(ctx, token, ws, "ls-remote", cloneURL, "refs/heads/"+exportBranch)
	if err != nil {
		return "", false, fmt.Errorf("ls-remote %s: %w", exportBranch, err)
	}
	if fields := strings.Fields(out); len(fields) > 0 {
		lease = fmt.Sprintf("--force-with-lease=refs/heads/%s:%s", exportBranch, fields[0])
	}
	if _, err := runGit(ctx, token, ws, "push", lease, cloneURL, "HEAD:refs/heads/"+exportBranch); err != nil {
		return "", false, fmt.Errorf("push %s: %w", exportBranch, err)
	}
	// The upstream MR carries the clean issue body only — no agent report
	// sections, no Gitea-internal directives.
	bodyForAPI := buildUpstreamPRBody(title, issueBody)
	link, err = createOrFindUpstreamPullRequest(ctx, s, owner, repo, exportBranch, base, msg, bodyForAPI)
	if err != nil {
		return "", false, fmt.Errorf("create upstream pull request: %w", err)
	}
	slog.Info("upstream delivery complete (pr)", "owner", owner, "repo", repo, "issue", index, "link", link)
	return link, true, nil
}

// ---- REST: open or reuse an upstream pull/merge request ----

// githubAPIRepo derives the API repository path (owner/repo) from the upstream
// clone URL — https://host/<owner>/<repo>(.git), ssh://git@host/<owner>/<repo>.git
// or scp-style git@host:<owner>/<repo>.git — so the Gitea "owner/repo" key may
// differ from the GitHub repository (e.g. fraq/ai-factory -> fraqtop/ai-factory).
// URLs that carry no such path (local file paths, bare roots) fall back to the
// Gitea owner/repo.
func githubAPIRepo(s upstreamRepoSettings, owner, repo string) (string, string) {
	raw := strings.TrimSpace(s.URL)
	var path string
	switch {
	case raw == "":
		return owner, repo
	case strings.Contains(raw, "://"):
		u, err := url.Parse(raw)
		if err != nil {
			return owner, repo
		}
		// Only network URLs carry an API repository path; file:// and other
		// schemes fall back to the Gitea owner/repo.
		if u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "ssh" {
			return owner, repo
		}
		path = u.Path
	case strings.Contains(raw, ":"):
		// scp-style: git@host:<owner>/<repo>.git
		_, path, _ = strings.Cut(raw, ":")
	default:
		return owner, repo
	}
	parts := strings.Split(strings.Trim(strings.TrimSuffix(path, ".git"), "/"), "/")
	if len(parts) < 2 {
		return owner, repo
	}
	return parts[len(parts)-2], parts[len(parts)-1]
}

// createOrFindUpstreamPullRequest reuses an existing open PR/MR for the branch
// pair when there is one, and creates it otherwise. A failed lookup is not
// fatal: creation follows and the provider rejects true duplicates. The GitHub
// API path comes from githubAPIRepo (the upstream URL), not the Gitea key;
// GitLab keeps its explicit project override (gitLabProject).
func createOrFindUpstreamPullRequest(ctx context.Context, s upstreamRepoSettings, owner, repo, head, base, title, body string) (string, error) {
	client := &http.Client{Timeout: dependencyCheckTimeout}
	if s.Provider == "gitlab" {
		if link, err := findGitLabMergeRequest(ctx, client, s, owner, repo, head, base); err != nil {
			slog.Warn("upstream merge request lookup failed; trying to create", "error", err)
		} else if link != "" {
			return link, nil
		}
		return createGitLabMergeRequest(ctx, client, s, owner, repo, head, base, title, body)
	}
	apiOwner, apiRepo := githubAPIRepo(s, owner, repo)
	if link, err := findGitHubPullRequest(ctx, client, s, apiOwner, apiRepo, head, base); err != nil {
		slog.Warn("upstream pull request lookup failed; trying to create", "error", err)
	} else if link != "" {
		return link, nil
	}
	return createGitHubPullRequest(ctx, client, s, apiOwner, apiRepo, head, base, title, body)
}

// upstreamAPICall performs one REST call against the upstream API and returns
// the decoded JSON body. The token rides in the provider's auth header (never
// in the URL, so git-style masking does not apply); error bodies are truncated.
func upstreamAPICall(ctx context.Context, client *http.Client, s upstreamRepoSettings, method, apiURL string, payload any) ([]byte, error) {
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("encode payload: %w", err)
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, apiURL, body)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	if token := s.token(); token != "" {
		if s.Provider == "gitlab" {
			req.Header.Set("PRIVATE-TOKEN", token)
		} else {
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		// Transport errors can echo request details (proxies, redirects); mask the
		// token exactly like the non-2xx branch below.
		return nil, fmt.Errorf("upstream api %s %s: %s", method, apiURL, maskSecret(err.Error(), s.token()))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("upstream api response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("upstream api %s %s: status %d: %s",
			method, apiURL, resp.StatusCode, maskSecret(strings.TrimSpace(string(data)), s.token()))
	}
	return data, nil
}

// findGitHubPullRequest looks up an open PR for the exact branch pair. The
// lookup is server-filtered (head=<owner>:<branch>, base=<base>) and paginated
// 100 at a time: an unfiltered list of open PRs misses older entries once the
// repo carries more open PRs than a single page (and risks 422s).
func findGitHubPullRequest(ctx context.Context, client *http.Client, s upstreamRepoSettings, owner, repo, head, base string) (string, error) {
	for page := 1; ; page++ {
		apiURL := fmt.Sprintf("%s/repos/%s/%s/pulls?state=open&head=%s&base=%s&per_page=100&page=%d",
			s.apiBase(), owner, repo,
			url.QueryEscape(owner+":"+head), url.QueryEscape(base), page)
		data, err := upstreamAPICall(ctx, client, s, http.MethodGet, apiURL, nil)
		if err != nil {
			return "", err
		}
		var pulls []struct {
			Number int    `json:"number"`
			Link   string `json:"html_url"`
			Head   struct {
				Ref string `json:"ref"`
			} `json:"head"`
			Base struct {
				Ref string `json:"ref"`
			} `json:"base"`
		}
		if err := json.UnmarshalRead(bytes.NewReader(data), &pulls); err != nil {
			return "", fmt.Errorf("decode pull requests: %w", err)
		}
		for _, p := range pulls {
			if p.Head.Ref == head && p.Base.Ref == base && p.Link != "" {
				return p.Link, nil
			}
		}
		// A short page means the last one.
		if len(pulls) < 100 {
			return "", nil
		}
	}
}

func createGitHubPullRequest(ctx context.Context, client *http.Client, s upstreamRepoSettings, owner, repo, head, base, title, body string) (string, error) {
	apiURL := fmt.Sprintf("%s/repos/%s/%s/pulls", s.apiBase(), owner, repo)
	data, err := upstreamAPICall(ctx, client, s, http.MethodPost, apiURL, map[string]any{
		"title": title,
		"head":  head,
		"base":  base,
		"body":  body,
	})
	if err != nil {
		return "", err
	}
	var pr struct {
		Number int    `json:"number"`
		Link   string `json:"html_url"`
	}
	if err := json.UnmarshalRead(bytes.NewReader(data), &pr); err != nil {
		return "", fmt.Errorf("decode pull request: %w", err)
	}
	return pr.Link, nil
}

// gitLabProject returns the GitLab project path: the configured project, or
// owner/repo. It is percent-encoded as one path segment for the API.
func gitLabProject(s upstreamRepoSettings, owner, repo string) string {
	return url.PathEscape(cmp.Or(strings.TrimSpace(s.Project), owner+"/"+repo))
}

// findGitLabMergeRequest looks up an open MR for the exact branch pair. The
// lookup is server-filtered (source/target branch) and paginated 100 at a time:
// the GitLab default of 20 per page misses older entries once the project
// carries more open MRs than a single page.
func findGitLabMergeRequest(ctx context.Context, client *http.Client, s upstreamRepoSettings, owner, repo, head, base string) (string, error) {
	for page := 1; ; page++ {
		apiURL := fmt.Sprintf("%s/projects/%s/merge_requests?state=opened&source_branch=%s&target_branch=%s&per_page=100&page=%d",
			s.apiBase(), gitLabProject(s, owner, repo),
			url.QueryEscape(head), url.QueryEscape(base), page)
		data, err := upstreamAPICall(ctx, client, s, http.MethodGet, apiURL, nil)
		if err != nil {
			return "", err
		}
		var mrs []struct {
			IID    int    `json:"iid"`
			Link   string `json:"web_url"`
			Target string `json:"target_branch"`
			Source string `json:"source_branch"`
		}
		if err := json.UnmarshalRead(bytes.NewReader(data), &mrs); err != nil {
			return "", fmt.Errorf("decode merge requests: %w", err)
		}
		for _, mr := range mrs {
			if mr.Source == head && mr.Target == base && mr.Link != "" {
				return mr.Link, nil
			}
		}
		// A short page means the last one.
		if len(mrs) < 100 {
			return "", nil
		}
	}
}

func createGitLabMergeRequest(ctx context.Context, client *http.Client, s upstreamRepoSettings, owner, repo, head, base, title, body string) (string, error) {
	apiURL := fmt.Sprintf("%s/projects/%s/merge_requests", s.apiBase(), gitLabProject(s, owner, repo))
	data, err := upstreamAPICall(ctx, client, s, http.MethodPost, apiURL, map[string]any{
		"source_branch": head,
		"target_branch": base,
		"title":         title,
		"description":   body,
	})
	if err != nil {
		return "", err
	}
	var mr struct {
		IID  int    `json:"iid"`
		Link string `json:"web_url"`
	}
	if err := json.UnmarshalRead(bytes.NewReader(data), &mr); err != nil {
		return "", fmt.Errorf("decode merge request: %w", err)
	}
	return mr.Link, nil
}

// ---- upstream PR sync (issue #37) ----
//
// A background loop reconciles every exported PR with its upstream fate: a
// merged/closed upstream PR closes the local artifacts, new human comments on
// an open one trigger an automatic revision round (capped), and comment cursors
// plus round counters persist in a state file so restarts never re-send old
// feedback or loop forever.

// maxUpstreamAutoRounds caps how many automatic revision rounds one upstream
// PR may trigger; after that the sync loop leaves it to humans. A manual
// ai-revise resets the counter.
const maxUpstreamAutoRounds = 3

// upstreamPRSyncInterval is the default tick of the sync loop, a package
// variable so tests can shorten it.
var upstreamPRSyncInterval = 3 * time.Minute

var (
	// upstreamIssueMentionRe matches explicit external issue references such
	// as "upstream issue: 37" or "external_issue #37".
	upstreamIssueMentionRe = regexp.MustCompile(`(?i)\b(?:upstream|external)[ _]+issue\s*[:=]?\s*#?(\d+)`)
	// upstreamIssueURLRe matches issue links, including GitLab's "/-/issues/N".
	upstreamIssueURLRe = regexp.MustCompile(`(?i)/(?:-/)?issues/(\d+)`)
	// importMarkerLineRe matches the exact "Upstream issue: #<N>" line the
	// importer writes into the body of an imported issue. Unlike
	// upstreamIssueMentionRe it is anchored to a whole line, so a stray link or
	// prose mention of another repository's issue never blocks an import.
	importMarkerLineRe = regexp.MustCompile(`(?i)^\s*upstream\s+issue\s*:\s*#?(\d+)\s*$`)
	// upstreamDirectiveLineRe matches issue-directive lines stripped from the
	// clean upstream body: they reference Gitea-internal numbers the upstream
	// cannot resolve ("Parent issue:", "Closes #N", "Fixes", "Resolves #N").
	upstreamDirectiveLineRe = regexp.MustCompile(`(?i)^\s*(?:parent\s+issue\s*:|closes\b|fixes\b|resolves\b)`)
)

// agentPRSectionHeaders are the buildPRBody section headers cut from the clean
// upstream body: agent reports are Gitea-internal process noise.
var agentPRSectionHeaders = []string{
	"## 🏗️ Дизайн и план (архитектор)",
	"## 💻 Реализация (кодер)",
	"## 🔍 Ревьюер",
}

// extractExternalIssueNumber finds the external (upstream) issue number in an
// issue title or body: an explicit "upstream/external issue" mention wins over
// an issues/<N> link (GitLab: /-/issues/<N>); the title is searched first.
// Returns "" when no explicit external number is present.
func extractExternalIssueNumber(title, body string) string {
	for _, text := range []string{title, body} {
		if m := upstreamIssueMentionRe.FindStringSubmatch(text); m != nil {
			if n, err := strconv.ParseInt(m[1], 10, 64); err == nil && n > 0 {
				return strconv.FormatInt(n, 10)
			}
		}
	}
	for _, text := range []string{title, body} {
		if m := upstreamIssueURLRe.FindStringSubmatch(text); m != nil {
			if n, err := strconv.ParseInt(m[1], 10, 64); err == nil && n > 0 {
				return strconv.FormatInt(n, 10)
			}
		}
	}
	return ""
}

// hasImportedUpstreamIssueMarker reports whether body carries the importer's own
// "Upstream issue: #<extNum>" marker line. Only a whole-line match counts, so an
// unrelated link to another repository's issue (or a prose mention) never blocks
// the import of the real external task.
func hasImportedUpstreamIssueMarker(body, extNum string) bool {
	if strings.TrimSpace(extNum) == "" {
		return false
	}
	for _, line := range strings.Split(body, "\n") {
		if m := importMarkerLineRe.FindStringSubmatch(line); m != nil && m[1] == extNum {
			return true
		}
	}
	return false
}

// upstreamIssueNumber resolves the issue number used for the export branch and
// the upstream commit/PR reference: the explicit external number when found,
// else the Gitea issue index.
func upstreamIssueNumber(ext string, index int64) string {
	if ext != "" {
		return ext
	}
	return strconv.FormatInt(index, 10)
}

// upstreamExportBranch is the export branch for an issue: export/issue-<N> with
// N the external number when explicitly mentioned, else the Gitea index. Never
// the Gitea-internal ai/ prefix — upstream must not see it.
func upstreamExportBranch(title, body string, giteaIndex int64) string {
	return fmt.Sprintf("export/issue-%s", upstreamIssueNumber(extractExternalIssueNumber(title, body), giteaIndex))
}

// buildUpstreamPRBody renders the clean upstream PR body: the issue body with
// the agent report sections cut, directive lines (Parent issue:, Closes, Fixes,
// Resolves #N) stripped, and "Closes #<ext>" prepended ONLY when an explicit
// external number was found — never the Gitea index, which would close a random
// upstream issue with the same number.
func buildUpstreamPRBody(title, issueBody string) string {
	ext := extractExternalIssueNumber(title, issueBody)
	var kept []string
	inAgentSection := false
	for _, line := range strings.Split(issueBody, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "## ") {
			inAgentSection = false
			for _, h := range agentPRSectionHeaders {
				if trimmed == h {
					inAgentSection = true
					break
				}
			}
			if inAgentSection {
				continue
			}
		}
		if inAgentSection || upstreamDirectiveLineRe.MatchString(line) {
			continue
		}
		// buildPRBody wraps the agent report sections in collapsible
		// <details>/<summary> tags; the tags outside a section (they precede
		// each section header) must not survive into the clean body.
		if strings.HasPrefix(trimmed, "<details") || strings.HasPrefix(trimmed, "<summary") ||
			strings.HasPrefix(trimmed, "</details>") || strings.HasPrefix(trimmed, "</summary>") {
			continue
		}
		kept = append(kept, line)
	}
	clean := strings.TrimSpace(strings.Join(kept, "\n"))
	if ext != "" {
		return fmt.Sprintf("Closes #%s\n\n%s", ext, clean)
	}
	return clean
}

// ---- persisted sync state ----

// upstreamSyncState is the persisted per-key state of the sync loop ("owner/
// repo#N"): comment cursors keep feedback from being re-sent after a restart,
// AutoRounds caps the automatic revision rounds.
type upstreamSyncState struct {
	LastIssueCommentID  int64 `json:"last_issue_comment_id"`
	LastReviewCommentID int64 `json:"last_review_comment_id"`
	LastReviewID        int64 `json:"last_review_id"`
	AutoRounds          int   `json:"auto_rounds"`
	// ImportedGiteaIssue is the local Gitea issue index an "import:owner/repo#N"
	// entry points at; informational — dedup never depends on it (the local
	// issue's "Upstream issue: #N" marker is the source of truth). Omitted when
	// zero so old sync entries decode and re-save unchanged.
	ImportedGiteaIssue int64 `json:"imported_gitea_issue,omitempty"`
}

// defaultUpstreamStateFilePath is ~/.local/share/ai-factory/upstream-state.json.
func defaultUpstreamStateFilePath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "share", "ai-factory", "upstream-state.json")
}

// loadUpstreamState reads the sync state file. A missing file is inert (empty
// map, nil error); malformed JSON is reported so the caller starts fresh
// instead of crashing the loop.
func loadUpstreamState(path string) (map[string]upstreamSyncState, error) {
	if strings.TrimSpace(path) == "" {
		return map[string]upstreamSyncState{}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]upstreamSyncState{}, nil
		}
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	state := map[string]upstreamSyncState{}
	if err := json.UnmarshalRead(strings.NewReader(string(data)), &state); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	return state, nil
}

// saveUpstreamState writes the state atomically: a temp file in the same
// directory followed by os.Rename, so a crash mid-write can never corrupt the
// state the next restart depends on.
func saveUpstreamState(path string, state map[string]upstreamSyncState) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	data, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("encode state: %w", err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".upstream-state-*.json")
	if err != nil {
		return fmt.Errorf("create temp state: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return fmt.Errorf("write temp state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("close temp state: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("rename state: %w", err)
	}
	return nil
}

// loadUpstreamStateLocked lazily loads the state file into o.upstreamState.
// The caller must hold o.upstreamStateMu.
func (o *orchestrator) loadUpstreamStateLocked() {
	if o.upstreamState != nil {
		return
	}
	state, err := loadUpstreamState(o.cfg.UpstreamsStateFile)
	if err != nil {
		slog.Warn("upstream state file ignored; starting fresh", "error", err)
		state = map[string]upstreamSyncState{}
	}
	o.upstreamState = state
}

// upstreamStateGet returns the state entry for key (zero value when unknown).
func (o *orchestrator) upstreamStateGet(key string) upstreamSyncState {
	o.upstreamStateMu.Lock()
	defer o.upstreamStateMu.Unlock()
	o.loadUpstreamStateLocked()
	return o.upstreamState[key]
}

// upstreamStateSet stores st for key and persists the whole map atomically.
func (o *orchestrator) upstreamStateSet(key string, st upstreamSyncState) {
	o.upstreamStateMu.Lock()
	defer o.upstreamStateMu.Unlock()
	o.loadUpstreamStateLocked()
	o.upstreamState[key] = st
	if err := saveUpstreamState(o.cfg.UpstreamsStateFile, o.upstreamState); err != nil {
		slog.Warn("save upstream state failed", "key", key, "error", err)
	}
}

// upstreamStateDelete removes the key and persists. Called when the upstream
// PR reached a terminal fate, so a re-delivered branch starts a fresh budget.
func (o *orchestrator) upstreamStateDelete(key string) {
	o.upstreamStateMu.Lock()
	defer o.upstreamStateMu.Unlock()
	o.loadUpstreamStateLocked()
	delete(o.upstreamState, key)
	if err := saveUpstreamState(o.cfg.UpstreamsStateFile, o.upstreamState); err != nil {
		slog.Warn("save upstream state failed", "error", err)
	}
}

// resetUpstreamAutoRounds zeroes the auto-round counter for key (a manual
// ai-revise grants a fresh budget); the cursors are kept so the sync loop does
// not re-send old comments. Creates no entry when the key is unknown.
func (o *orchestrator) resetUpstreamAutoRounds(key string) {
	o.upstreamStateMu.Lock()
	defer o.upstreamStateMu.Unlock()
	o.loadUpstreamStateLocked()
	st, ok := o.upstreamState[key]
	if !ok {
		return
	}
	st.AutoRounds = 0
	o.upstreamState[key] = st
	if err := saveUpstreamState(o.cfg.UpstreamsStateFile, o.upstreamState); err != nil {
		slog.Warn("save upstream state failed", "key", key, "error", err)
	}
}

// tokenOwnerLogin returns the login of the upstream API token's owner (GitHub
// "login", GitLab "username"), cached per API base and token env so the sync
// loop can filter the token's own comments out of human feedback without
// re-querying. Two entries sharing one api_base but using different token_env
// are different accounts: their logins must not collide in the cache.
func (o *orchestrator) tokenOwnerLogin(ctx context.Context, client *http.Client, s upstreamRepoSettings) string {
	base := s.apiBase()
	cacheKey := base + "|" + strings.TrimSpace(s.TokenEnv)
	o.upstreamOwnerMu.Lock()
	if o.upstreamOwnerCache == nil {
		o.upstreamOwnerCache = map[string]string{}
	}
	login := o.upstreamOwnerCache[cacheKey]
	o.upstreamOwnerMu.Unlock()
	if login != "" {
		return login
	}
	data, err := upstreamAPICall(ctx, client, s, http.MethodGet, base+"/user", nil)
	if err != nil {
		slog.Warn("upstream token owner lookup failed", "error", err)
		return ""
	}
	var u struct {
		Login    string `json:"login"`
		Username string `json:"username"`
	}
	if err := json.UnmarshalRead(bytes.NewReader(data), &u); err != nil {
		slog.Warn("decode upstream user", "error", err)
		return ""
	}
	login = cmp.Or(u.Login, u.Username)
	if login != "" {
		o.upstreamOwnerMu.Lock()
		o.upstreamOwnerCache[cacheKey] = login
		o.upstreamOwnerMu.Unlock()
	}
	return login
}

// ---- upstream PR fate lookup ----

// upstreamPRInfo is the upstream fate of one export branch: open, merged or
// closed, plus the PR number and web link.
type upstreamPRInfo struct {
	state  string // open | merged | closed
	number int64
	link   string
}

// lookupUpstreamPR finds the upstream PR/MR for the export branch in any state
// (GitHub state=all, GitLab state=all) and reports its fate. The lookup is
// server-filtered (GitHub head=<owner>:<branch>&base=<base>, GitLab
// source_branch=<head>&target_branch=<base>) and paginated 100 at a time; the
// final branch-pair match is client-side (a head branch may exist for several
// PRs over time), so every page is walked and the most relevant match wins: an
// open PR/MR beats any terminal one, and among equals the higher number/iid (the
// newer entry) — an old closed PR on the same export branch must not shadow a
// new open one. GitHub's list endpoint has no boolean "merged" field — merged
// PRs carry merged_at — so both fields are decoded to tell merged from closed.
func lookupUpstreamPR(ctx context.Context, client *http.Client, s upstreamRepoSettings, owner, repo, head, base string) (upstreamPRInfo, error) {
	if s.Provider == "gitlab" {
		project := gitLabProject(s, owner, repo)
		var best *upstreamPRInfo
		for page := 1; ; page++ {
			apiURL := fmt.Sprintf("%s/projects/%s/merge_requests?state=all&source_branch=%s&target_branch=%s&per_page=100&page=%d",
				s.apiBase(), project, url.QueryEscape(head), url.QueryEscape(base), page)
			data, err := upstreamAPICall(ctx, client, s, http.MethodGet, apiURL, nil)
			if err != nil {
				return upstreamPRInfo{}, err
			}
			var mrs []struct {
				IID    int    `json:"iid"`
				Link   string `json:"web_url"`
				State  string `json:"state"`
				Source string `json:"source_branch"`
				Target string `json:"target_branch"`
			}
			if err := json.UnmarshalRead(bytes.NewReader(data), &mrs); err != nil {
				return upstreamPRInfo{}, fmt.Errorf("decode merge requests: %w", err)
			}
			for _, mr := range mrs {
				if mr.Source == head && mr.Target == base && mr.Link != "" {
					best = preferUpstreamPR(best, upstreamPRInfo{state: gitLabPRState(mr.State), number: int64(mr.IID), link: mr.Link})
				}
			}
			if len(mrs) < 100 {
				return derefUpstreamPR(best), nil
			}
		}
	}
	apiOwner, apiRepo := githubAPIRepo(s, owner, repo)
	var best *upstreamPRInfo
	for page := 1; ; page++ {
		apiURL := fmt.Sprintf("%s/repos/%s/%s/pulls?state=all&head=%s&base=%s&per_page=100&page=%d",
			s.apiBase(), apiOwner, apiRepo,
			url.QueryEscape(apiOwner+":"+head), url.QueryEscape(base), page)
		data, err := upstreamAPICall(ctx, client, s, http.MethodGet, apiURL, nil)
		if err != nil {
			return upstreamPRInfo{}, err
		}
		var pulls []struct {
			Number   int     `json:"number"`
			Link     string  `json:"html_url"`
			State    string  `json:"state"`
			Merged   bool    `json:"merged"`
			MergedAt *string `json:"merged_at"`
			Head     struct {
				Ref string `json:"ref"`
			} `json:"head"`
			Base struct {
				Ref string `json:"ref"`
			} `json:"base"`
		}
		if err := json.UnmarshalRead(bytes.NewReader(data), &pulls); err != nil {
			return upstreamPRInfo{}, fmt.Errorf("decode pull requests: %w", err)
		}
		for _, p := range pulls {
			// base.ref is a client-side defense-in-depth check on top of the
			// server-side base filter; a missing base.ref (test fixtures or
			// proxies) matches any base.
			if p.Head.Ref == head && (p.Base.Ref == "" || p.Base.Ref == base) && p.Link != "" {
				state := "open"
				if p.State == "closed" && (p.Merged || (p.MergedAt != nil && strings.TrimSpace(*p.MergedAt) != "")) {
					state = "merged"
				} else if p.State == "closed" {
					state = "closed"
				}
				best = preferUpstreamPR(best, upstreamPRInfo{state: state, number: int64(p.Number), link: p.Link})
			}
		}
		if len(pulls) < 100 {
			return derefUpstreamPR(best), nil
		}
	}
}

// preferUpstreamPR keeps the more relevant of two branch-pair matches: an open
// PR/MR wins over any terminal one, and among equals the higher number/iid (the
// newer entry) wins. A nil current simply adopts the candidate.
func preferUpstreamPR(cur *upstreamPRInfo, cand upstreamPRInfo) *upstreamPRInfo {
	if cur == nil {
		return &cand
	}
	curOpen, candOpen := cur.state == "open", cand.state == "open"
	if curOpen != candOpen {
		if candOpen {
			return &cand
		}
		return cur
	}
	if cand.number > cur.number {
		return &cand
	}
	return cur
}

// derefUpstreamPR turns the winner of preferUpstreamPR into the zero value when
// no branch-pair match was found at all.
func derefUpstreamPR(best *upstreamPRInfo) upstreamPRInfo {
	if best == nil {
		return upstreamPRInfo{}
	}
	return *best
}

// gitLabPRState maps a GitLab MR state to the sync loop's fate vocabulary.
func gitLabPRState(state string) string {
	switch state {
	case "merged":
		return "merged"
	case "closed", "locked":
		return "closed"
	default:
		return "open"
	}
}

// ---- upstream comment collection ----

// upstreamComment is one human comment on the upstream PR.
type upstreamComment struct {
	ID    int64
	Login string
	Body  string
}

// upstreamCursors are the per-category cursors a pass advances to: the maximum
// comment id seen (including filtered bot/orchestrator ones, so they are never
// re-fetched).
type upstreamCursors struct{ issue, reviewComment, review int64 }

// fetchUpstreamComments pages one comments endpoint 100 at a time and returns
// the entries above cursor that pass the human filter (non-empty body, not the
// token owner, not an orchestrator service comment). The returned maxID is the
// highest id seen on the wire, filtered or not.
func fetchUpstreamComments(ctx context.Context, client *http.Client, s upstreamRepoSettings, apiURL string, cursor int64, ownerLogin string) ([]upstreamComment, int64, error) {
	var kept []upstreamComment
	var maxID int64
	for page := 1; ; page++ {
		pageURL := apiURL
		if strings.Contains(pageURL, "?") {
			pageURL += fmt.Sprintf("&per_page=100&page=%d", page)
		} else {
			pageURL += fmt.Sprintf("?per_page=100&page=%d", page)
		}
		data, err := upstreamAPICall(ctx, client, s, http.MethodGet, pageURL, nil)
		if err != nil {
			return nil, 0, err
		}
		var cs []struct {
			ID   int64  `json:"id"`
			Body string `json:"body"`
			User struct {
				Login string `json:"login"`
			} `json:"user"`
			Author struct {
				Username string `json:"username"`
			} `json:"author"`
			System bool `json:"system"`
		}
		if err := json.UnmarshalRead(bytes.NewReader(data), &cs); err != nil {
			return nil, 0, fmt.Errorf("decode comments: %w", err)
		}
		for _, c := range cs {
			if c.ID > maxID {
				maxID = c.ID
			}
			if c.ID <= cursor || c.System || strings.TrimSpace(c.Body) == "" {
				continue
			}
			login := cmp.Or(c.User.Login, c.Author.Username)
			if ownerLogin != "" && strings.EqualFold(login, ownerLogin) {
				continue
			}
			if isOrchestratorComment(c.Body) {
				continue
			}
			kept = append(kept, upstreamComment{ID: c.ID, Login: login, Body: strings.TrimSpace(c.Body)})
		}
		if len(cs) < 100 {
			return kept, maxID, nil
		}
	}
}

// formatUpstreamFeedback assembles the collected comments into the revision
// feedback block handed to the coder (same shape as collectHumanFeedback's).
func formatUpstreamFeedback(issueComments, reviewComments, reviews []upstreamComment) string {
	var b strings.Builder
	sections := []struct {
		header string
		list   []upstreamComment
	}{
		{"## Upstream PR Discussion", issueComments},
		{"## Upstream PR Review Comments", reviewComments},
		{"## Upstream PR Reviews", reviews},
	}
	for _, sec := range sections {
		if len(sec.list) == 0 {
			continue
		}
		fmt.Fprintf(&b, "%s\n\n", sec.header)
		for _, c := range sec.list {
			fmt.Fprintf(&b, "- **%s** (#%d): %s\n", c.Login, c.ID, c.Body)
		}
		b.WriteString("\n")
	}
	return strings.TrimSpace(b.String())
}

// ---- the sync loop ----

// runUpstreamPRSync is the background loop reconciling every exported PR with
// its upstream fate. It runs on reindexCtx (cancelled at shutdown) and ticks on
// cfg.UpstreamPRSyncMinutes (the package variable upstreamPRSyncInterval is the
// fallback used by tests).
func (o *orchestrator) runUpstreamPRSync(ctx context.Context) {
	interval := upstreamPRSyncInterval
	if o.cfg.UpstreamPRSyncMinutes > 0 {
		interval = time.Duration(o.cfg.UpstreamPRSyncMinutes) * time.Minute
	}
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		o.syncUpstreamPRs(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// syncUpstreamPRs performs one pass over every configured upstream repository.
func (o *orchestrator) syncUpstreamPRs(ctx context.Context) {
	repos, err := loadUpstreamReposFile(o.cfg.UpstreamsFile)
	if err != nil {
		slog.Warn("upstream sync: upstreams file ignored", "error", err)
		return
	}
	for key := range repos {
		owner, repo, _ := strings.Cut(key, "/")
		if owner == "" || repo == "" {
			continue
		}
		o.syncUpstreamRepo(ctx, key, owner, repo)
		if ctx.Err() != nil {
			return
		}
	}
}

// syncUpstreamRepo walks the open ai/ PRs of one repo and reconciles each
// against its upstream PR/MR. Per-PR settings are re-resolved from the
// upstreams file inside syncOneUpstreamPR, so no snapshot is passed in.
func (o *orchestrator) syncUpstreamRepo(ctx context.Context, key, owner, repo string) {
	gitea, err := codegitea.NewClient(o.cfg.GiteaURL, codegitea.SetToken(o.cfg.GiteaToken),
		codegitea.SetHTTPClient(&http.Client{Timeout: dependencyCheckTimeout}))
	if err != nil {
		slog.Warn("upstream sync: gitea client", "repo", key, "error", err)
		return
	}
	api := &http.Client{Timeout: dependencyCheckTimeout}
	for page := 1; ; page++ {
		prs, _, err := gitea.ListRepoPullRequests(owner, repo, codegitea.ListPullRequestsOptions{
			State:       codegitea.StateOpen,
			ListOptions: codegitea.ListOptions{Page: page, PageSize: 50},
		})
		if err != nil {
			slog.Warn("upstream sync: list open PRs", "repo", key, "page", page, "error", err)
			return
		}
		for _, pr := range prs {
			if pr == nil || pr.Head == nil {
				continue
			}
			idx, ok, perr := parseAiIssueBranch(pr.Head.Ref)
			if perr != nil || !ok {
				continue
			}
			o.syncOneUpstreamPR(ctx, gitea, api, owner, repo, pr, idx)
			if ctx.Err() != nil {
				return
			}
		}
		if len(prs) < 50 {
			return
		}
	}
}

// syncOneUpstreamPR reconciles one exported PR: skip when its issue already has
// a queued/running task, resolve the delivery mode from the issue labels, look
// up the upstream fate and act on it. The repo settings come from the fresh
// resolveTaskExport read of the upstreams file — never from the snapshot taken
// at tick start — so a base_branch/api_base edit between ticks takes effect on
// the next PR without a restart.
func (o *orchestrator) syncOneUpstreamPR(ctx context.Context, gitea *codegitea.Client, api *http.Client, owner, repo string, pr *codegitea.PullRequest, idx int64) {
	stateKey := fmt.Sprintf("%s/%s#%d", owner, repo, idx)
	if o.store.contains(stateKey) {
		return
	}
	issue, _, err := gitea.GetIssue(owner, repo, idx)
	if err != nil {
		slog.Warn("upstream sync: fetch source issue", "owner", owner, "repo", repo, "issue", idx, "error", err)
		return
	}
	hasLocalOnly, hasPushMain, hasUpstreamPR := false, false, false
	for _, l := range issue.Labels {
		switch l.Name {
		case labelAILocalOnly:
			hasLocalOnly = true
		case labelAIPushMain:
			hasPushMain = true
		case labelAIUpstreamPR:
			hasUpstreamPR = true
		}
	}
	target := resolveTaskExport(o.cfg.UpstreamsFile, owner+"/"+repo, hasLocalOnly, hasPushMain, hasUpstreamPR)
	// An entry without url resolves a mode but has no remote to query — skip it
	// exactly like prepareWorkspace and deliverUpstreamAndNotify do.
	if !target.delivers() || target.mode != exportPR {
		return
	}
	head := upstreamExportBranch(issue.Title, issue.Body, idx)
	info, err := lookupUpstreamPR(ctx, api, target.settings, owner, repo, head, target.settings.baseBranch())
	if err != nil {
		slog.Warn("upstream sync: lookup export PR", "owner", owner, "repo", repo, "issue", idx, "error", err)
		return
	}
	if info.number == 0 && info.link == "" {
		return // no upstream PR for this branch yet
	}
	switch info.state {
	case "merged":
		o.finishUpstreamPR(ctx, gitea, owner, repo, pr, idx, info.link, true)
	case "closed":
		o.finishUpstreamPR(ctx, gitea, owner, repo, pr, idx, info.link, false)
	case "open":
		o.reviseFromUpstream(ctx, gitea, api, target.settings, owner, repo, pr, idx, issue, info, target)
	}
}

// finishUpstreamPR reconciles a merged or closed upstream PR/MR: ready-for-human
// comes off the PR and the issue, the upstream link is commented, the local PR
// is closed (never merged — the upstream merge is the merge) and, when merged,
// the source issue is closed too: Gitea's issues "closed" webhook then fires
// unblockDependents. The state key is dropped either way.
func (o *orchestrator) finishUpstreamPR(ctx context.Context, gitea *codegitea.Client, owner, repo string, pr *codegitea.PullRequest, idx int64, link string, merged bool) {
	// Resolve the ready-for-human label ID once: both removals below share it.
	readyID := int64(0)
	if labels, _, err := gitea.ListRepoLabels(owner, repo, codegitea.ListLabelsOptions{}); err != nil {
		slog.Warn("upstream sync: list labels", "owner", owner, "repo", repo, "error", err)
	} else {
		for _, l := range labels {
			if l.Name == labelReadyHuman {
				readyID = l.ID
				break
			}
		}
	}
	if readyID > 0 {
		// Gitea may reject issue-style label removal on PRs; warn only.
		for _, index := range []int64{pr.Index, idx} {
			if err := removeIssueLabel(ctx, gitea, owner, repo, index, readyID); err != nil {
				slog.Warn("upstream sync: remove ready-for-human", "owner", owner, "repo", repo, "index", index, "error", err)
			}
		}
	}
	if merged {
		commentIssue(gitea, owner, repo, idx, fmt.Sprintf("✅ Апстрим Pull Request смержен: %s", link))
	} else {
		commentIssue(gitea, owner, repo, idx, fmt.Sprintf("ℹ️ Апстрим Pull Request закрыт без слияния: %s", link))
	}
	closed := codegitea.StateClosed
	if _, _, err := gitea.EditPullRequest(owner, repo, pr.Index, codegitea.EditPullRequestOption{State: &closed}); err != nil {
		slog.Warn("upstream sync: close local PR", "owner", owner, "repo", repo, "pr", pr.Index, "error", err)
	}
	if merged {
		if _, _, err := gitea.EditIssue(owner, repo, idx, codegitea.EditIssueOption{State: &closed}); err != nil {
			slog.Warn("upstream sync: close source issue", "owner", owner, "repo", repo, "issue", idx, "error", err)
		}
	}
	o.upstreamStateDelete(fmt.Sprintf("%s/%s#%d", owner, repo, idx))
	terminal := "closed"
	if merged {
		terminal = "merged"
	}
	slog.Info("upstream sync: upstream PR terminal", "owner", owner, "repo", repo, "issue", idx, "pr", pr.Index, "state", terminal)
}

// reviseFromUpstream queues an automatic revision when an open upstream PR
// carries new human comments: collect strictly-above-cursor comments, filter
// the token owner and orchestrator chatter, hand the feedback to the coder via
// task.externalFeedback and advance the cursors + round counter atomically. The
// already-fetched source issue rides along so the queued task carries its
// title/body (GET /status shows the heading and processIssue skips a second
// GetIssue).
func (o *orchestrator) reviseFromUpstream(ctx context.Context, gitea *codegitea.Client, api *http.Client, s upstreamRepoSettings, owner, repo string, pr *codegitea.PullRequest, idx int64, issue *codegitea.Issue, info upstreamPRInfo, target exportTarget) {
	stateKey := fmt.Sprintf("%s/%s#%d", owner, repo, idx)
	st := o.upstreamStateGet(stateKey)
	if st.AutoRounds >= maxUpstreamAutoRounds {
		slog.Info("upstream sync: auto rounds exhausted", "owner", owner, "repo", repo, "issue", idx, "rounds", st.AutoRounds)
		return
	}
	ownerLogin := o.tokenOwnerLogin(ctx, api, s)
	issueComments, issueCursor, err := o.upstreamIssueComments(ctx, api, s, owner, repo, info.number, ownerLogin, st)
	if err != nil {
		slog.Warn("upstream sync: collect comments", "owner", owner, "repo", repo, "issue", idx, "error", err)
		return
	}
	feedback := formatUpstreamFeedback(issueComments, nil, nil)
	cursors := upstreamCursors{issue: issueCursor}
	if s.Provider != "gitlab" {
		apiOwner, apiRepo := githubAPIRepo(s, owner, repo)
		reviewComments, rcCursor, err := fetchUpstreamComments(ctx, api, s,
			fmt.Sprintf("%s/repos/%s/%s/pulls/%d/comments", s.apiBase(), apiOwner, apiRepo, info.number), st.LastReviewCommentID, ownerLogin)
		if err != nil {
			slog.Warn("upstream sync: collect review comments", "owner", owner, "repo", repo, "issue", idx, "error", err)
			return
		}
		reviews, rCursor, err := fetchUpstreamComments(ctx, api, s,
			fmt.Sprintf("%s/repos/%s/%s/pulls/%d/reviews", s.apiBase(), apiOwner, apiRepo, info.number), st.LastReviewID, ownerLogin)
		if err != nil {
			slog.Warn("upstream sync: collect reviews", "owner", owner, "repo", repo, "issue", idx, "error", err)
			return
		}
		feedback = formatUpstreamFeedback(issueComments, reviewComments, reviews)
		cursors = upstreamCursors{issue: issueCursor, reviewComment: rcCursor, review: rCursor}
	}
	if strings.TrimSpace(feedback) == "" {
		// Nothing new from humans, but the cursors may have moved past comments
		// that were filtered out (token owner, orchestrator chatter): persist them
		// so they are never re-fetched. No round is consumed and no task queued.
		if cursors.issue > st.LastIssueCommentID || cursors.reviewComment > st.LastReviewCommentID || cursors.review > st.LastReviewID {
			// Monotonic per field: an empty thread on one endpoint must never
			// roll back a cursor saved by an earlier pass.
			st.LastIssueCommentID = max(st.LastIssueCommentID, cursors.issue)
			st.LastReviewCommentID = max(st.LastReviewCommentID, cursors.reviewComment)
			st.LastReviewID = max(st.LastReviewID, cursors.review)
			o.upstreamStateSet(stateKey, st)
			slog.Info("upstream sync: cursors advanced without feedback", "owner", owner, "repo", repo, "issue", idx)
		}
		return
	}
	if o.draining.Load() {
		return
	}
	if !o.store.try(stateKey) {
		slog.Info("upstream sync: task already queued or running; skip", "key", stateKey)
		return
	}
	t := task{
		key:              stateKey,
		owner:            owner,
		repo:             repo,
		index:            idx,
		title:            issue.Title,
		body:             issue.Body,
		skipArchitect:    true,
		isRevision:       true,
		autoMerge:        false,
		prIndex:          pr.Index,
		export:           target,
		externalFeedback: feedback,
	}
	if !o.taskQueue.tryEnqueue(t) {
		// Queue full: release the dedup key and leave the cursors unadvanced so
		// the comments are picked up on the next pass.
		o.store.release(stateKey)
		slog.Info("upstream sync: queue full; cursors not advanced", "key", stateKey)
		return
	}
	commentIssue(gitea, owner, repo, idx, "🔁 Замечания из апстримного Pull Request — запускаю доработку.")
	st.AutoRounds++
	// Monotonic per field (see the empty-feedback branch above): a thread that
	// came back empty here must not roll back cursors saved earlier.
	st.LastIssueCommentID = max(st.LastIssueCommentID, cursors.issue)
	st.LastReviewCommentID = max(st.LastReviewCommentID, cursors.reviewComment)
	st.LastReviewID = max(st.LastReviewID, cursors.review)
	o.upstreamStateSet(stateKey, st)
	slog.Info("upstream sync: revision queued", "owner", owner, "repo", repo, "issue", idx, "pr", pr.Index, "round", st.AutoRounds)
}

// upstreamIssueComments fetches the issue/notes thread of the upstream PR:
// GitHub issues comments, GitLab non-system MR notes.
func (o *orchestrator) upstreamIssueComments(ctx context.Context, api *http.Client, s upstreamRepoSettings, owner, repo string, number int64, ownerLogin string, st upstreamSyncState) ([]upstreamComment, int64, error) {
	if s.Provider == "gitlab" {
		return fetchUpstreamComments(ctx, api, s,
			fmt.Sprintf("%s/projects/%s/merge_requests/%d/notes", s.apiBase(), gitLabProject(s, owner, repo), number), st.LastIssueCommentID, ownerLogin)
	}
	apiOwner, apiRepo := githubAPIRepo(s, owner, repo)
	return fetchUpstreamComments(ctx, api, s,
		fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments", s.apiBase(), apiOwner, apiRepo, number), st.LastIssueCommentID, ownerLogin)
}

// ---- upstream issue import (issue #50) ----

// upstreamIssuePollInterval is the default tick of the import poller, a package
// variable so tests can shorten it.
var upstreamIssuePollInterval = 5 * time.Minute

// upstreamIssueRef is one open external issue assigned to the token owner:
// Number is the external issue number (GitHub "number", GitLab "iid"), Link the
// web URL to embed in the imported Gitea issue body.
type upstreamIssueRef struct {
	Number int64
	Title  string
	Body   string
	Link   string
}

// fetchAssignedUpstreamIssues pages through the open issues of the upstream
// repo assigned to login (100 per page until a short page). GitHub surfaces PRs
// through its issues endpoint, so entries with a non-null pull_request are
// dropped. The API repo path comes from githubAPIRepo (GitHub) or the project
// override (GitLab); errors propagate for the caller to warn and skip the repo.
func fetchAssignedUpstreamIssues(ctx context.Context, client *http.Client, s upstreamRepoSettings, owner, repo, login string) ([]upstreamIssueRef, error) {
	if s.Provider == "gitlab" {
		project := gitLabProject(s, owner, repo)
		var out []upstreamIssueRef
		for page := 1; ; page++ {
			apiURL := fmt.Sprintf("%s/projects/%s/issues?state=opened&assignee_username=%s&per_page=100&page=%d",
				s.apiBase(), project, url.QueryEscape(login), page)
			data, err := upstreamAPICall(ctx, client, s, http.MethodGet, apiURL, nil)
			if err != nil {
				return nil, err
			}
			var items []struct {
				IID   int64  `json:"iid"`
				Title string `json:"title"`
				Body  string `json:"description"`
				Link  string `json:"web_url"`
			}
			if err := json.UnmarshalRead(bytes.NewReader(data), &items); err != nil {
				return nil, fmt.Errorf("decode issues: %w", err)
			}
			for _, it := range items {
				out = append(out, upstreamIssueRef{Number: it.IID, Title: it.Title, Body: it.Body, Link: it.Link})
			}
			if len(items) < 100 {
				return out, nil
			}
		}
	}
	apiOwner, apiRepo := githubAPIRepo(s, owner, repo)
	var out []upstreamIssueRef
	for page := 1; ; page++ {
		apiURL := fmt.Sprintf("%s/repos/%s/%s/issues?state=open&assignee=%s&per_page=100&page=%d",
			s.apiBase(), apiOwner, apiRepo, url.QueryEscape(login), page)
		data, err := upstreamAPICall(ctx, client, s, http.MethodGet, apiURL, nil)
		if err != nil {
			return nil, err
		}
		var items []struct {
			Number      int64     `json:"number"`
			Title       string    `json:"title"`
			Body        string    `json:"body"`
			Link        string    `json:"html_url"`
			PullRequest *struct{} `json:"pull_request"`
		}
		if err := json.UnmarshalRead(bytes.NewReader(data), &items); err != nil {
			return nil, fmt.Errorf("decode issues: %w", err)
		}
		for _, it := range items {
			if it.PullRequest != nil {
				continue // GitHub returns PRs through the issues endpoint too
			}
			out = append(out, upstreamIssueRef{Number: it.Number, Title: it.Title, Body: it.Body, Link: it.Link})
		}
		if len(items) < 100 {
			return out, nil
		}
	}
}

// runUpstreamIssuePoll is the background loop importing open external issues
// assigned to the token owner into local Gitea. It runs on reindexCtx (cancelled
// at shutdown) and ticks on cfg.UpstreamIssuePollMinutes (the package variable
// upstreamIssuePollInterval is the fallback used by tests).
func (o *orchestrator) runUpstreamIssuePoll(ctx context.Context) {
	interval := upstreamIssuePollInterval
	if o.cfg.UpstreamIssuePollMinutes > 0 {
		interval = time.Duration(o.cfg.UpstreamIssuePollMinutes) * time.Minute
	}
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		o.pollUpstreamIssues(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// pollUpstreamIssues performs one pass over every configured upstream repo with
// import_assigned opted in and a URL: fetch the open issues assigned to the
// token owner and import the not-yet-imported ones into Gitea. A repo whose
// owner login or issue list cannot be resolved is warned about and skipped; one
// failed repo never aborts the pass.
func (o *orchestrator) pollUpstreamIssues(ctx context.Context) {
	repos, err := loadUpstreamReposFile(o.cfg.UpstreamsFile)
	if err != nil {
		slog.Warn("upstream issue poll: upstreams file ignored", "error", err)
		return
	}
	api := &http.Client{Timeout: dependencyCheckTimeout}
	for key, s := range repos {
		owner, repo, _ := strings.Cut(key, "/")
		if owner == "" || repo == "" || !s.ImportAssigned || strings.TrimSpace(s.URL) == "" {
			continue
		}
		o.pollUpstreamRepoIssues(ctx, api, key, owner, repo, s)
		if ctx.Err() != nil {
			return
		}
	}
}

// pollUpstreamRepoIssues imports the open external issues of one repo assigned
// to the token owner into local Gitea. The Gitea client is created per repo pass
// exactly like the PR sync loop does.
func (o *orchestrator) pollUpstreamRepoIssues(ctx context.Context, api *http.Client, key, owner, repo string, s upstreamRepoSettings) {
	gitea, err := codegitea.NewClient(o.cfg.GiteaURL, codegitea.SetToken(o.cfg.GiteaToken),
		codegitea.SetHTTPClient(&http.Client{Timeout: dependencyCheckTimeout}))
	if err != nil {
		slog.Warn("upstream issue poll: gitea client", "repo", key, "error", err)
		return
	}
	login := o.tokenOwnerLogin(ctx, api, s)
	if strings.TrimSpace(login) == "" {
		slog.Warn("upstream issue poll: token owner login unavailable, skipping repo",
			"repo", key, "token", maskSecret(cmp.Or(s.token(), "<empty>"), s.token()))
		return
	}
	exts, err := fetchAssignedUpstreamIssues(ctx, api, s, owner, repo, login)
	if err != nil {
		slog.Warn("upstream issue poll: fetch assigned issues", "repo", key, "error", err)
		return
	}
	for _, ext := range exts {
		if ext.Number <= 0 {
			continue
		}
		o.importUpstreamIssue(ctx, gitea, owner, repo, ext)
		if ctx.Err() != nil {
			return
		}
	}
}

// importUpstreamIssue creates the local Gitea issue for one external issue:
// both pipeline labels in a single request (no label_updated race), the
// "Upstream issue: #<N>" marker in the body so extractExternalIssueNumber,
// upstreamExportBranch and buildUpstreamPRBody bind the external PR back to it,
// and the import recorded atomically in the state file under "import:owner/repo#N".
// Dedup is state-key based, and even with a lost state file the local issue scan
// for the marker line prevents a duplicate and restores the entry.
func (o *orchestrator) importUpstreamIssue(ctx context.Context, gitea *codegitea.Client, owner, repo string, ext upstreamIssueRef) {
	key := fmt.Sprintf("import:%s/%s#%d", owner, repo, ext.Number)
	if o.upstreamStateGet(key).ImportedGiteaIssue > 0 {
		return
	}
	extNum := strconv.FormatInt(ext.Number, 10)
	for page := 1; ; page++ {
		issues, _, err := gitea.ListRepoIssues(owner, repo, codegitea.ListIssueOption{
			State:       codegitea.StateType("all"),
			Type:        codegitea.IssueTypeIssue,
			ListOptions: codegitea.ListOptions{Page: page, PageSize: 50},
		})
		if err != nil {
			slog.Warn("upstream issue import: list local issues", "owner", owner, "repo", repo, "error", err)
			return
		}
		for _, issue := range issues {
			if issue == nil || !hasImportedUpstreamIssueMarker(issue.Body, extNum) {
				continue
			}
			// Already imported (the state file may have been deleted): restore
			// the entry instead of creating a duplicate.
			o.upstreamStateSet(key, upstreamSyncState{ImportedGiteaIssue: issue.Index})
			return
		}
		if len(issues) < 50 {
			break
		}
	}
	autoID, err := ensureLabel(ctx, gitea, owner, repo, labelAIAuto, colorAIAuto, descAIAuto)
	if err != nil {
		slog.Warn("upstream issue import: ensure ai-auto label", "owner", owner, "repo", repo, "error", err)
		return
	}
	upstreamPRID, err := ensureLabel(ctx, gitea, owner, repo, labelAIUpstreamPR, colorAIUpstreamPR, descAIUpstreamPR)
	if err != nil {
		slog.Warn("upstream issue import: ensure ai-upstream-pr label", "owner", owner, "repo", repo, "error", err)
		return
	}
	var body strings.Builder
	fmt.Fprintf(&body, "Upstream issue: #%s\n", extNum)
	if link := strings.TrimSpace(ext.Link); link != "" {
		fmt.Fprintf(&body, "%s\n", link)
	}
	fmt.Fprintf(&body, "\n%s", ext.Body)
	issue, _, err := gitea.CreateIssue(owner, repo, codegitea.CreateIssueOption{
		Title:  ext.Title,
		Body:   body.String(),
		Labels: []int64{autoID, upstreamPRID},
	})
	if err != nil {
		slog.Warn("upstream issue import: create gitea issue", "owner", owner, "repo", repo, "upstream_issue", ext.Number, "error", err)
		return
	}
	o.upstreamStateSet(key, upstreamSyncState{ImportedGiteaIssue: issue.Index})
	slog.Info("upstream issue imported", "owner", owner, "repo", repo, "upstream_issue", ext.Number, "gitea_issue", issue.Index)
}
