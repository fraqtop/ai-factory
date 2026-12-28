package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	codegitea "code.gitea.io/sdk/gitea"
)

// TestFindOpenPullRequestPaginates: a match on the second page must be found —
// the first page is full (50 PRs, no match), the second carries the branch.
func TestFindOpenPullRequestPaginates(t *testing.T) {
	var mu sync.Mutex
	var pages []int
	srv := httptest.NewServer(giteaVersionHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/pulls") {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		mu.Lock()
		pages = append(pages, page)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if page == 1 {
			prs := make([]string, 50)
			for i := range prs {
				prs[i] = fmt.Sprintf(`{"number": %d, "head": {"ref": "other/branch-%d", "sha": "sha-%d"}}`, i+1, i, i)
			}
			_, _ = w.Write([]byte("[" + strings.Join(prs, ",") + "]"))
			return
		}
		_, _ = w.Write([]byte(`[{"number": 99, "head": {"ref": "ai/issue-7", "sha": "sha-99"}}]`))
	}))
	t.Cleanup(srv.Close)
	client, err := codegitea.NewClient(srv.URL, codegitea.SetToken("tok"))
	if err != nil {
		t.Fatalf("gitea client: %v", err)
	}
	idx, err := findOpenPullRequest(client, "o", "r", "ai/issue-7")
	if err != nil {
		t.Fatalf("findOpenPullRequest: %v", err)
	}
	if idx != 99 {
		t.Errorf("index = %d, want 99", idx)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(pages) != 2 || pages[0] != 1 || pages[1] != 2 {
		t.Errorf("pages queried = %v, want [1 2]", pages)
	}
}

// TestFindOpenPullRequestStopsAfterShortPage: no match anywhere — a full first
// page is followed by an empty second page, and the scan stops there.
func TestFindOpenPullRequestStopsAfterShortPage(t *testing.T) {
	var mu sync.Mutex
	var pages []int
	srv := httptest.NewServer(giteaVersionHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/pulls") {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		mu.Lock()
		pages = append(pages, page)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if page == 1 {
			prs := make([]string, 50)
			for i := range prs {
				prs[i] = fmt.Sprintf(`{"number": %d, "head": {"ref": "other/branch-%d", "sha": "sha-%d"}}`, i+1, i, i)
			}
			_, _ = w.Write([]byte("[" + strings.Join(prs, ",") + "]"))
			return
		}
		_, _ = w.Write([]byte(`[]`))
	}))
	t.Cleanup(srv.Close)
	client, err := codegitea.NewClient(srv.URL, codegitea.SetToken("tok"))
	if err != nil {
		t.Fatalf("gitea client: %v", err)
	}
	idx, err := findOpenPullRequest(client, "o", "r", "ai/issue-7")
	if err != nil {
		t.Fatalf("findOpenPullRequest: %v", err)
	}
	if idx != 0 {
		t.Errorf("index = %d, want 0", idx)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(pages) != 2 || pages[0] != 1 || pages[1] != 2 {
		t.Errorf("pages queried = %v, want [1 2]", pages)
	}
}
