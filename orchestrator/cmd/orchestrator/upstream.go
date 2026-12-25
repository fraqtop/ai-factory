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
	"strings"
	"time"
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

// syncUpstreamBaseBranch fetches the upstream base branch into its own
// refs/remotes/upstream/<base> ref — strictly, never with --force: a divergence
// between the Gitea origin and the upstream warns and is skipped so the task
// continues on the local main. The Gitea origin/main ref is never touched.
// Returns true when the fetch succeeded. Called from prepareWorkspace in pr
// mode, which seeds a new task branch from the synced ref.
func syncUpstreamBaseBranch(ctx context.Context, ws string, s upstreamRepoSettings) bool {
	token := s.token()
	base := s.baseBranch()
	ref := fmt.Sprintf("refs/heads/%s:refs/remotes/upstream/%s", base, base)
	if _, err := runGit(ctx, token, ws, "fetch", s.gitURL(token), ref); err != nil {
		slog.Warn("upstream base branch sync failed; continuing with local origin/main",
			"branch", base, "error", err)
		return false
	}
	return true
}

// deliverToUpstream pushes the task branch to the configured remote repo as a
// single squash commit ("feat: <title> (#<N>)"). push_main pushes it straight
// onto the upstream base branch; pr pushes an export/issue-<N> branch and
// opens (or reuses) an upstream pull/merge request, returning its web link.
// pushed is true when something was delivered; (false, nil) means the upstream
// base already carried the work and there was nothing to push. The workspace
// is left on the task branch. Errors are reported to the caller, which
// comments and warns without failing the task.
func (o *orchestrator) deliverToUpstream(ctx context.Context, export exportTarget, owner, repo string, index int64, branch, title, prBody string) (link string, pushed bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, upstreamDeliveryTimeout)
	defer cancel()
	s := export.settings
	ws := workspaceDir(o.cfg.WorkspacesDir, repo, index)
	token := s.token()
	cloneURL := s.gitURL(token)
	base := s.baseBranch()
	exportBranch := fmt.Sprintf("export/issue-%d", index)
	msg := fmt.Sprintf("feat: %s (#%d)", title, index)

	// Fresh base from the upstream, then the export branch off it. The local
	// origin/main (Gitea) is never merged into or modified here.
	if _, err := runGit(ctx, token, ws, "fetch", cloneURL, fmt.Sprintf("refs/heads/%s", base)); err != nil {
		return "", false, fmt.Errorf("fetch upstream %s: %w", base, err)
	}
	if _, err := runGit(ctx, token, ws, "checkout", "-B", exportBranch, "FETCH_HEAD"); err != nil {
		_, _ = runGit(ctx, token, ws, "checkout", branch)
		return "", false, fmt.Errorf("checkout %s: %w", exportBranch, err)
	}
	// From here on the workspace sits on the export branch: restore the task
	// branch on every exit (success, error, or panic) exactly once, so no path
	// can leave the pipeline workspace stranded on the export branch.
	defer func() { _, _ = runGit(ctx, token, ws, "checkout", branch) }()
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
	link, err = createOrFindUpstreamPullRequest(ctx, s, owner, repo, exportBranch, base, msg, prBody)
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
		return nil, fmt.Errorf("upstream api %s %s: %w", method, apiURL, err)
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
