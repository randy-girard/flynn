package githubapp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

type fakeSuite struct {
	Status     string
	Runs       int
	App        string
	Conclusion string
}

func (s fakeSuite) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]interface{}{
		"status": s.Status, "conclusion": s.Conclusion, "latest_check_runs_count": s.Runs, "app": map[string]string{"slug": s.App},
	})
}

// checksAPI is GitHub for one commit without legacy statuses. It pages lists
// at 100, like GitHub.
func checksAPI(t *testing.T, runs []CheckRun, suites []fakeSuite) *Client {
	t.Helper()
	var srv *httptest.Server
	page := func(w http.ResponseWriter, r *http.Request, key string, n int, item func(int) interface{}) {
		p, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if p < 1 {
			p = 1
		}
		size, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
		if size < 1 {
			size = 30
		}
		items := []interface{}{}
		for i := (p - 1) * size; i < n && i < p*size; i++ {
			items = append(items, item(i))
		}
		if p*size < n {
			w.Header().Set("Link", fmt.Sprintf(`<%s%s?per_page=%d&page=%d>; rel="next", <%s%s?page=9>; rel="last"`, srv.URL, r.URL.Path, size, p+1, srv.URL, r.URL.Path))
		}
		if key == "" {
			_ = json.NewEncoder(w).Encode(items)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"total_count": n, key: items})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/app/installations/7/access_tokens", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"token":"ghs_x"}`))
	})
	mux.HandleFunc("/repos/acme/app/commits/abc/check-runs", func(w http.ResponseWriter, r *http.Request) {
		page(w, r, "check_runs", len(runs), func(i int) interface{} {
			return map[string]string{"status": runs[i].Status, "conclusion": runs[i].Conclusion}
		})
	})
	mux.HandleFunc("/repos/acme/app/commits/abc/check-suites", func(w http.ResponseWriter, r *http.Request) {
		page(w, r, "check_suites", len(suites), func(i int) interface{} { return suites[i] })
	})
	mux.HandleFunc("/repos/acme/app/commits/abc/status", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"state":"pending","total_count":0,"statuses":[]}`))
	})
	mux.HandleFunc("/app/installations", func(w http.ResponseWriter, r *http.Request) {
		page(w, r, "", 130, func(i int) interface{} { return map[string]int{"id": i + 1} })
	})
	mux.HandleFunc("/installation/repositories", func(w http.ResponseWriter, r *http.Request) {
		page(w, r, "repositories", 250, func(i int) interface{} {
			return map[string]string{"name": fmt.Sprintf("r%d", i), "full_name": fmt.Sprintf("acme/r%d", i)}
		})
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return NewClient(srv.URL, 1, func() (string, error) { return "jwt", nil }, srv.Client())
}

func TestChecksForSHAActionsOnlyRepoPasses(t *testing.T) {
	passed := CheckRun{Status: "completed", Conclusion: "success"}
	failed := CheckRun{Status: "completed", Conclusion: "failure"}
	many := func(last CheckRun) []CheckRun {
		runs := make([]CheckRun, 0, 101)
		for i := 0; i < 100; i++ {
			runs = append(runs, passed)
		}
		return append(runs, last)
	}
	for _, tc := range []struct {
		name   string
		runs   []CheckRun
		suites []fakeSuite
		want   CheckState
	}{
		{"done", []CheckRun{passed, passed}, []fakeSuite{{Status: "completed", Runs: 2}}, CheckPassed},
		// A job with needs: has no check run until the jobs before it finish.
		// The suite of its workflow is still in progress then.
		{"between two jobs", []CheckRun{passed}, []fakeSuite{{Status: "in_progress", Runs: 1}}, CheckPending},
		{"second workflow", []CheckRun{passed}, []fakeSuite{{Status: "completed", Runs: 1}, {Status: "queued", Runs: 1}}, CheckPending},
		// GitHub opens an empty suite for every app that can write checks.
		// An app that never reports leaves it queued.
		{"empty suite of another app", []CheckRun{passed}, []fakeSuite{{Status: "completed", Runs: 1}, {Status: "queued", Runs: 0}}, CheckPassed},
		// Actions opens a suite only for a workflow that runs, so its empty suite
		// is one whose first job has not started.
		{"workflow without a job yet", []CheckRun{passed}, []fakeSuite{{Status: "completed", Runs: 1, App: "github-actions"}, {Status: "queued", App: "github-actions"}}, CheckPending},
		// A workflow file that is not valid never gets a run.
		{"workflow that cannot start", []CheckRun{passed}, []fakeSuite{{Status: "completed", Runs: 1, App: "ci"}, {Status: "completed", App: "github-actions", Conclusion: "startup_failure"}}, CheckFailed},
		{"workflow that cannot start, old name", []CheckRun{passed}, []fakeSuite{{Status: "completed", App: "github-actions", Conclusion: "failure"}}, CheckFailed},
		{"failed before an open one", []CheckRun{passed}, []fakeSuite{{Status: "completed", App: "github-actions", Conclusion: "failure"}, {Status: "queued", App: "github-actions"}}, CheckFailed},
		{"workflow that had nothing to do", []CheckRun{passed}, []fakeSuite{{Status: "completed", App: "github-actions", Conclusion: "skipped"}}, CheckPassed},
		{"empty failed suite of another app", []CheckRun{passed}, []fakeSuite{{Status: "completed", App: "ci", Conclusion: "failure"}}, CheckPassed},
		{"failed in an open suite", []CheckRun{failed}, []fakeSuite{{Status: "in_progress", Runs: 1}}, CheckFailed},
		{"nothing yet", nil, []fakeSuite{{Status: "queued", Runs: 0}}, CheckPending},
		{"failure on page two", many(failed), []fakeSuite{{Status: "completed", Runs: 101}}, CheckFailed},
		{"101 passed", many(passed), []fakeSuite{{Status: "completed", Runs: 101}}, CheckPassed},
	} {
		got, err := checksAPI(t, tc.runs, tc.suites).ChecksForSHA(7, "acme", "app", "abc")
		if err != nil || got != tc.want {
			t.Errorf("%s: %s %v, want %s", tc.name, got, err, tc.want)
		}
	}
}

func TestListReposFollowsPagination(t *testing.T) {
	c := checksAPI(t, nil, nil)
	repos, err := c.ListRepos(7)
	if err != nil || len(repos) != 250 || repos[249].FullName != "acme/r249" {
		t.Errorf("%d repos, %v", len(repos), err)
	}
	insts, err := c.ListInstallations()
	if err != nil || len(insts) != 130 || insts[129].ID != 130 {
		t.Errorf("%d installations, %v", len(insts), err)
	}
}

// The host of a URL has no case, and api_url is typed by hand.
func TestPaginationIgnoresTheCaseOfTheHost(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") != "2" {
			w.Header().Set("Link", "<"+strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)+`/app/installations?page=2>; rel="next"`)
		}
		_, _ = w.Write([]byte(`[{"id":1}]`))
	}))
	defer srv.Close()
	base := strings.Replace(srv.URL, "127.0.0.1", "LocalHost", 1)
	c := NewClient(base, 1, func() (string, error) { return "jwt", nil }, srv.Client())
	if insts, err := c.ListInstallations(); err != nil || len(insts) != 2 {
		t.Errorf("%d installations, %v", len(insts), err)
	}
}

// The token goes with every request, so a next link must stay on the API host.
func TestPaginationStaysOnTheAPIHost(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the token was sent to another host")
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Link", "<"+other.URL+`/app/installations?page=2>; rel="next"`)
		_, _ = w.Write([]byte(`[{"id":1}]`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, 1, func() (string, error) { return "jwt", nil }, srv.Client())
	if insts, err := c.ListInstallations(); err == nil {
		t.Errorf("no error, %d installations", len(insts))
	}
}
