package eligibility

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/howlcipher/Career_Agent_Core/pkg/storage"
)

// Note: `var` regex block folded cleanly to stay compact.
var reqIDRe = regexp.MustCompile(`(?i)(?:jobs?|postings?|req|positions?|opening)/([A-Za-z0-9\-_]+)`)
var htmlStripRe = regexp.MustCompile(`(?s)<[^>]+>`)

// CanonicalRequisitionKey produces a stable per-applicant dedup key from
// employer + normalized requisition ID or normalized URL.
func CanonicalRequisitionKey(company, rawURL, externalReqID string) string {
	normComp := strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(company))), "-")
	normURL := storage.NormalizeURL(rawURL)
	reqID := strings.TrimSpace(strings.ToLower(externalReqID))
	if reqID == "" {
		if m := reqIDRe.FindStringSubmatch(normURL); len(m) > 1 {
			reqID = strings.ToLower(m[1])
		}
	}
	if normComp != "" && reqID != "" {
		return normComp + "::" + reqID
	}
	sum := sha256.Sum256([]byte(normURL))
	return "url::" + hex.EncodeToString(sum[:8])
}

type SourceFetchResult struct {
	Source   string    `json:"source"`
	Postings []Posting `json:"postings"`
	Error    string    `json:"error,omitempty"`
}

func StripHTML(s string) string {
	return strings.TrimSpace(html.UnescapeString(htmlStripRe.ReplaceAllString(s, " ")))
}

func fetchBoardJSON[T any](client *http.Client, source, endpoint string, out *T) error {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("request %s: %w", source, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("fetch %s: %w", source, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("%s returned HTTP %d", source, resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(out); err != nil {
		return fmt.Errorf("decode %s: %w", source, err)
	}
	return nil
}

func fetchBoardResult[T any](client *http.Client, source, endpoint string, mapJobs func(T, string) []Posting) SourceFetchResult {
	res := SourceFetchResult{Source: source}
	var payload T
	if err := fetchBoardJSON(client, res.Source, endpoint, &payload); err != nil {
		res.Error = err.Error()
		return res
	}
	res.Postings = mapJobs(payload, time.Now().UTC().Format(time.RFC3339))
	return res
}

// FetchGreenhouseBoard polls a public Greenhouse board JSON feed.
func FetchGreenhouseBoard(client *http.Client, boardSlug string) SourceFetchResult {
	type ghResp struct {
		Jobs []struct {
			Title       string `json:"title"`
			AbsoluteURL string `json:"absolute_url"`
			UpdatedAt   string `json:"updated_at"`
			Content     string `json:"content"`
			Location    struct {
				Name string `json:"name"`
			} `json:"location"`
		} `json:"jobs"`
	}
	source := "greenhouse:" + boardSlug
	endpoint := fmt.Sprintf("https://boards-api.greenhouse.io/v1/boards/%s/jobs?content=true", url.PathEscape(boardSlug))
	return fetchBoardResult(client, source, endpoint, func(payload ghResp, now string) []Posting {
		var out []Posting
		for _, j := range payload.Jobs {
			out = append(out, Posting{
				Company: boardSlug, Title: j.Title, URL: storage.NormalizeURL(j.AbsoluteURL),
				Source: source, Location: j.Location.Name, Description: StripHTML(j.Content),
				RemoteClaimed: strings.Contains(strings.ToLower(j.Location.Name), "remote"),
				DirectApply:   true, PostedAt: j.UpdatedAt, ObservedAt: now,
			})
		}
		return out
	})
}

// FetchLeverBoard polls a public Lever JSON postings feed.
func FetchLeverBoard(client *http.Client, boardSlug string) SourceFetchResult {
	type leverJob struct {
		Text             string `json:"text"`
		HostedURL        string `json:"hostedUrl"`
		ApplyURL         string `json:"applyUrl"`
		WorkplaceType    string `json:"workplaceType"`
		DescriptionPlain string `json:"descriptionPlain"`
		CreatedAt        int64  `json:"createdAt"`
		Categories       struct {
			Location   string `json:"location"`
			Commitment string `json:"commitment"`
		} `json:"categories"`
	}
	source := "lever:" + boardSlug
	endpoint := fmt.Sprintf("https://api.lever.co/v0/postings/%s?mode=json", url.PathEscape(boardSlug))
	return fetchBoardResult(client, source, endpoint, func(jobs []leverJob, now string) []Posting {
		var out []Posting
		for _, j := range jobs {
			apply := j.ApplyURL
			if apply == "" {
				apply = j.HostedURL
			}
			posted := ""
			if j.CreatedAt > 0 {
				posted = time.UnixMilli(j.CreatedAt).UTC().Format(time.RFC3339)
			}
			out = append(out, Posting{
				Company: boardSlug, Title: j.Text, URL: storage.NormalizeURL(apply),
				Source: source, Location: j.Categories.Location, EmploymentText: j.Categories.Commitment,
				Description:   j.DescriptionPlain,
				RemoteClaimed: strings.EqualFold(j.WorkplaceType, "remote") || strings.Contains(strings.ToLower(j.Categories.Location), "remote"),
				DirectApply:   true, PostedAt: posted, ObservedAt: now,
			})
		}
		return out
	})
}

// FetchAshbyBoard polls a public Ashby posting API feed.
func FetchAshbyBoard(client *http.Client, boardSlug string) SourceFetchResult {
	type ashbyResp struct {
		Jobs []struct {
			Title            string `json:"title"`
			Location         string `json:"location"`
			EmploymentType   string `json:"employmentType"`
			IsRemote         bool   `json:"isRemote"`
			JobURL           string `json:"jobUrl"`
			ApplyURL         string `json:"applyUrl"`
			PublishedAt      string `json:"publishedAt"`
			DescriptionPlain string `json:"descriptionPlain"`
			Compensation     struct {
				Summary string `json:"compensationTierSummary"`
			} `json:"compensation"`
		} `json:"jobs"`
	}
	source := "ashby:" + boardSlug
	endpoint := fmt.Sprintf("https://api.ashbyhq.com/posting-api/job-board/%s?includeCompensation=true", url.PathEscape(boardSlug))
	return fetchBoardResult(client, source, endpoint, func(payload ashbyResp, now string) []Posting {
		var out []Posting
		for _, j := range payload.Jobs {
			apply := j.ApplyURL
			if apply == "" {
				apply = j.JobURL
			}
			out = append(out, Posting{
				Company: boardSlug, Title: j.Title, URL: storage.NormalizeURL(apply),
				Source: source, Location: j.Location, EmploymentText: j.EmploymentType,
				SalaryText: j.Compensation.Summary, Description: j.DescriptionPlain,
				RemoteClaimed: j.IsRemote || strings.Contains(strings.ToLower(j.Location), "remote"),
				DirectApply:   true, PostedAt: j.PublishedAt, ObservedAt: now,
			})
		}
		return out
	})
}

// ImportPostingsFile loads manually supplied postings from a JSON array or
// single JSON object file when agent web access is unavailable.
func ImportPostingsFile(path string) ([]Posting, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(string(raw))
	now := time.Now().UTC().Format(time.RFC3339)
	var list []Posting
	if strings.HasPrefix(trimmed, "[") {
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil, fmt.Errorf("parse postings array: %w", err)
		}
	} else {
		var single Posting
		if err := json.Unmarshal(raw, &single); err != nil {
			return nil, fmt.Errorf("parse posting object: %w", err)
		}
		list = []Posting{single}
	}
	for i := range list {
		list[i].URL = storage.NormalizeURL(list[i].URL)
		if list[i].Source == "" {
			list[i].Source = "manual_import"
		}
		if list[i].ObservedAt == "" {
			list[i].ObservedAt = now
		}
	}
	return list, nil
}
