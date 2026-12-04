package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/shangai2405/paychaos/internal/ingest"
)

// commentMarker identifies paychaos's pull-request comment, so each run
// edits the same comment instead of adding a new one.
const commentMarker = "<!-- paychaos-verdict -->"

// detectCI reads the environment of GitHub Actions or GitLab CI. It returns
// nil outside CI. Only standard, documented variables are used.
func detectCI(getenv func(string) string) *ingest.CI {
	switch {
	case getenv("GITHUB_ACTIONS") == "true":
		c := &ingest.CI{
			Provider: "github",
			Repo:     getenv("GITHUB_REPOSITORY"),
			Commit:   getenv("GITHUB_SHA"),
			Branch:   getenv("GITHUB_REF_NAME"),
		}
		if server, run := getenv("GITHUB_SERVER_URL"), getenv("GITHUB_RUN_ID"); server != "" && run != "" && c.Repo != "" {
			c.URL = fmt.Sprintf("%s/%s/actions/runs/%s", server, c.Repo, run)
		}
		// The event payload has the pull request number, its head commit
		// (GITHUB_SHA is a merge commit for pull_request events) and the
		// repository's default branch.
		if p := getenv("GITHUB_EVENT_PATH"); p != "" {
			if b, err := os.ReadFile(p); err == nil {
				var ev struct {
					PullRequest *struct {
						Number int `json:"number"`
						Head   struct {
							Ref string `json:"ref"`
							SHA string `json:"sha"`
						} `json:"head"`
						Base struct {
							Ref string `json:"ref"`
						} `json:"base"`
					} `json:"pull_request"`
					Repository struct {
						DefaultBranch string `json:"default_branch"`
					} `json:"repository"`
				}
				if json.Unmarshal(b, &ev) == nil {
					c.DefaultBranch = ev.Repository.DefaultBranch
					if pr := ev.PullRequest; pr != nil {
						c.PRNumber = pr.Number
						c.Branch = pr.Head.Ref
						c.BaseBranch = pr.Base.Ref
						if pr.Head.SHA != "" {
							c.Commit = pr.Head.SHA
						}
					}
				}
			}
		}
		if c.BaseBranch == "" {
			c.BaseBranch = getenv("GITHUB_BASE_REF")
		}
		if h := getenv("GITHUB_HEAD_REF"); h != "" && c.PRNumber != 0 {
			c.Branch = h
		}
		return c
	case getenv("GITLAB_CI") == "true":
		c := &ingest.CI{
			Provider:      "gitlab",
			Repo:          getenv("CI_PROJECT_PATH"),
			Commit:        getenv("CI_COMMIT_SHA"),
			Branch:        getenv("CI_COMMIT_REF_NAME"),
			DefaultBranch: getenv("CI_DEFAULT_BRANCH"),
			URL:           getenv("CI_PIPELINE_URL"),
		}
		if iid, err := strconv.Atoi(getenv("CI_MERGE_REQUEST_IID")); err == nil && iid > 0 {
			c.PRNumber = iid
			c.BaseBranch = getenv("CI_MERGE_REQUEST_TARGET_BRANCH_NAME")
			if src := getenv("CI_MERGE_REQUEST_SOURCE_BRANCH_NAME"); src != "" {
				c.Branch = src
			}
		}
		return c
	}
	return nil
}

// commentBody is the pull-request comment: marker, verdict, links.
func commentBody(v ingest.Verdict, runURL string, ci *ingest.CI) string {
	var b strings.Builder
	b.WriteString(commentMarker + "\n")
	b.WriteString(strings.TrimSpace(v.Markdown))
	b.WriteString("\n\n")
	links := []string{}
	if runURL != "" {
		links = append(links, fmt.Sprintf("[Open this run in paychaos](%s)", runURL))
	}
	if ci != nil && ci.URL != "" {
		links = append(links, fmt.Sprintf("[CI job](%s)", ci.URL))
	}
	if len(links) > 0 {
		b.WriteString(strings.Join(links, " · ") + "\n")
	}
	return b.String()
}

// githubComment creates or updates paychaos's comment on a pull request. It
// uses the job's own token (GITHUB_TOKEN with pull-requests: write); paychaos
// never stores a GitHub credential.
func githubComment(ctx context.Context, client *http.Client, apiURL, repo string, pr int, token, body string) (string, error) {
	if apiURL == "" {
		apiURL = "https://api.github.com"
	}
	apiURL = strings.TrimSuffix(apiURL, "/")
	do := func(method, url string, payload any) (*http.Response, []byte, error) {
		var rd io.Reader
		if payload != nil {
			b, _ := json.Marshal(payload)
			rd = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(ctx, method, url, rd)
		if err != nil {
			return nil, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, nil, err
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		if resp.StatusCode >= 300 {
			return resp, out, fmt.Errorf("%s %s: %d %s", method, url, resp.StatusCode, strings.TrimSpace(string(out)))
		}
		return resp, out, nil
	}

	// Find our earlier comment (newest pages are not needed: 10 pages of 100
	// covers any realistic pull request).
	existing := int64(0)
	for page := 1; page <= 10 && existing == 0; page++ {
		_, out, err := do(http.MethodGet, fmt.Sprintf("%s/repos/%s/issues/%d/comments?per_page=100&page=%d", apiURL, repo, pr, page), nil)
		if err != nil {
			return "", err
		}
		var cs []struct {
			ID   int64  `json:"id"`
			Body string `json:"body"`
		}
		if err := json.Unmarshal(out, &cs); err != nil {
			return "", err
		}
		for _, c := range cs {
			if strings.Contains(c.Body, commentMarker) {
				existing = c.ID
				break
			}
		}
		if len(cs) < 100 {
			break
		}
	}
	var (
		out []byte
		err error
	)
	if existing != 0 {
		_, out, err = do(http.MethodPatch, fmt.Sprintf("%s/repos/%s/issues/comments/%d", apiURL, repo, existing), map[string]string{"body": body})
	} else {
		_, out, err = do(http.MethodPost, fmt.Sprintf("%s/repos/%s/issues/%d/comments", apiURL, repo, pr), map[string]string{"body": body})
	}
	if err != nil {
		return "", err
	}
	var c struct {
		HTMLURL string `json:"html_url"`
	}
	_ = json.Unmarshal(out, &c)
	return c.HTMLURL, nil
}

// failPolicy decides the exit status from a run's findings and verdict.
type failPolicy string

const (
	failHigh    failPolicy = "high"     // any HIGH finding in this run
	failNewHigh failPolicy = "new-high" // a HIGH problem the baseline did not have
	failNewAny  failPolicy = "new-any"  // any problem the baseline did not have
	failNone    failPolicy = "none"
)

func parseFailPolicy(s string) (failPolicy, error) {
	switch p := failPolicy(strings.ToLower(s)); p {
	case failHigh, failNewHigh, failNewAny, failNone:
		return p, nil
	}
	return "", fmt.Errorf("-fail-on must be high, new-high, new-any or none, not %q", s)
}

func (p failPolicy) needsVerdict() bool { return p == failNewHigh || p == failNewAny }

// fails applies the policy. v is nil when no verdict could be obtained; the
// "new" policies then fall back to failing on any HIGH finding, because
// passing silently would hide exactly what CI is there to catch.
func (p failPolicy) fails(hasHigh bool, v *ingest.Verdict) bool {
	switch p {
	case failNone:
		return false
	case failHigh:
		return hasHigh
	}
	if v == nil {
		return hasHigh
	}
	if p == failNewAny {
		return len(v.New) > 0
	}
	return v.WorstNew == "HIGH"
}

// verdictTimeout bounds how long CI waits for the verdict and the comment.
const verdictTimeout = 30 * time.Second
