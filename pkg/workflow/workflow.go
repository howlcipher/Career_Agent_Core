package workflow

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/howlcipher/Career_Agent_Core/pkg/eligibility"
	"github.com/howlcipher/Career_Agent_Core/pkg/evidence"
	"github.com/howlcipher/Career_Agent_Core/pkg/storage"
	"github.com/howlcipher/Career_Agent_Core/pkg/workspace"
)

const (
	StateDiscovered              = "DISCOVERED"
	StateQualified               = "QUALIFIED"
	StateNeedsVerification       = "NEEDS_VERIFICATION"
	StateRejected                = "REJECTED"
	StatePrepared                = "PREPARED"
	StateAwaitingPrefillApproval = "AWAITING_PREFILL_APPROVAL"
	StateNeedsHuman              = "NEEDS_HUMAN"
	StateReadyForSubmission      = "READY_FOR_SUBMISSION"
	StateSubmissionUnconfirmed   = "SUBMISSION_UNCONFIRMED"
	StateConfirmed               = "CONFIRMED"
	StateExpired                 = "EXPIRED"
)

var (
	ErrStaleStateVersion = errors.New("stale expected_state_version")
	ErrApplicantMismatch = errors.New("applicant_id mismatch")
	ErrPolicyOverride    = errors.New("agent output cannot alter hard filters, approvals, or confirmation")
)

type Store struct {
	Paths  workspace.ApplicantPaths
	Config *workspace.Config
	DB     *sql.DB
}

func OpenStore(dataRoot, applicantID string, requireConfirmed bool) (*Store, error) {
	paths, err := workspace.PathsFor(dataRoot, applicantID)
	if err != nil {
		return nil, err
	}
	cfg, err := workspace.LoadConfig(paths.ConfigPath)
	if err != nil {
		return nil, fmt.Errorf("load applicant config (%s): %w", paths.ConfigPath, err)
	}
	if issues := workspace.ValidateConfig(cfg, applicantID, requireConfirmed); len(issues) > 0 {
		return nil, fmt.Errorf("config invalid: %s — %s (remedy: %s)", issues[0].Field, issues[0].Issue, issues[0].Remedy)
	}
	db, err := workspace.OpenApplicantDB(paths)
	if err != nil {
		return nil, err
	}
	return &Store{Paths: paths, Config: cfg, DB: db}, nil
}

func (s *Store) Close() error {
	if s == nil || s.DB == nil {
		return nil
	}
	return s.DB.Close()
}

func (s *Store) ActiveCampaign() (string, workspace.CampaignConfig) {
	name := s.Config.ActiveCampaign
	return name, s.Config.Campaigns[name]
}

type ScreenSummary struct {
	ApplicantID        string            `json:"applicant_id"`
	Campaign           string            `json:"campaign"`
	Imported           int               `json:"imported"`
	DuplicatesSkipped  int               `json:"duplicates_skipped"`
	Qualified          int               `json:"qualified"`
	NeedsVerification  int               `json:"needs_verification"`
	Rejected           int               `json:"rejected"`
	ResumedInProgress  int               `json:"resumed_in_progress"`
	BatchCap           int               `json:"batch_cap"`
	RemainingBatchSlot int               `json:"remaining_batch_slots"`
	SampleRejections   map[string]string `json:"sample_rejections,omitempty"`
}

func EvidenceTerms(snap *evidence.SourceSnapshot) []string {
	if snap == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, item := range snap.Items {
		for _, kw := range item.Keywords {
			if kw != "" && !seen[strings.ToLower(kw)] {
				seen[strings.ToLower(kw)] = true
				out = append(out, kw)
			}
		}
	}
	return out
}

// ImportAndScreen evaluates postings strictly for this applicant and campaign,
// deduplicating across campaigns within the same applicant only.
func (s *Store) ImportAndScreen(postings []eligibility.Posting, snap *evidence.SourceSnapshot) (ScreenSummary, error) {
	campName, camp := s.ActiveCampaign()
	sum := ScreenSummary{
		ApplicantID:      s.Config.Applicant.ID,
		Campaign:         campName,
		BatchCap:         camp.BatchSize,
		SampleRejections: map[string]string{},
	}
	rev := ""
	if snap != nil {
		rev = snap.Revision
	}
	terms := EvidenceTerms(snap)
	now := time.Now().UTC().Format(time.RFC3339)

	for _, p := range postings {
		p.URL = storage.NormalizeURL(p.URL)
		reqKey := eligibility.CanonicalRequisitionKey(p.Company, p.URL, "")
		var existingID, existingState string
		err := s.DB.QueryRow(`SELECT id, state FROM workflow_jobs WHERE applicant_id = ? AND requisition_key = ?`, s.Config.Applicant.ID, reqKey).Scan(&existingID, &existingState)
		if err == nil {
			sum.DuplicatesSkipped++
			continue
		}

		res := eligibility.Evaluate(p, camp, terms)
		idHash := sha256.Sum256([]byte(s.Config.Applicant.ID + "|" + reqKey))
		jobID := "job-" + hex.EncodeToString(idHash[:6])
		rawJSON, _ := json.Marshal(p)
		_, insErr := s.DB.Exec(`INSERT INTO workflow_jobs
			(id, applicant_id, campaign_id, requisition_key, canonical_url, company, title, source, source_url,
			 source_revision, discovered_at, posted_at, location, description, raw_json, state, state_version,
			 rank_score, strongest_evidence, biggest_gap, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?)`,
			jobID, s.Config.Applicant.ID, campName, reqKey, p.URL, p.Company, p.Title, p.Source, p.URL,
			rev, now, p.PostedAt, p.Location, p.Description, string(rawJSON), res.Verdict,
			res.Score, res.StrongestEvidence, res.BiggestHonestGap, now,
		)
		if insErr != nil {
			sum.DuplicatesSkipped++
			continue
		}
		for _, a := range res.Audits {
			_, _ = s.DB.Exec(`INSERT INTO eligibility_audit (applicant_id, job_id, rule, posting_text, source, observed_at, outcome, reason) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				s.Config.Applicant.ID, jobID, a.Rule, a.PostingText, a.Source, a.ObservedAt, a.Outcome, a.Reason)
		}
		sum.Imported++
		switch res.Verdict {
		case StateQualified:
			sum.Qualified++
		case StateNeedsVerification:
			sum.NeedsVerification++
		case StateRejected:
			sum.Rejected++
			if len(sum.SampleRejections) < 5 {
				for _, a := range res.Audits {
					if a.Outcome == eligibility.VerdictRejected {
						sum.SampleRejections[p.Company] = a.Rule + ": " + a.Reason
						break
					}
				}
			}
		}
	}
	resumed, _ := s.countResumedInProgress()
	sum.ResumedInProgress = resumed
	sum.RemainingBatchSlot = camp.BatchSize - resumed
	if sum.RemainingBatchSlot < 0 {
		sum.RemainingBatchSlot = 0
	}
	return sum, nil
}

func (s *Store) countResumedInProgress() (int, error) {
	var n int
	err := s.DB.QueryRow(`SELECT COUNT(*) FROM workflow_jobs WHERE applicant_id = ? AND state IN (?, ?, ?, ?)`,
		s.Config.Applicant.ID, StatePrepared, StateAwaitingPrefillApproval, StateNeedsHuman, StateReadyForSubmission).Scan(&n)
	return n, err
}

// JobRow is a minimal read projection of workflow_jobs.
type JobRow struct {
	ID                string  `json:"id"`
	ApplicantID       string  `json:"applicant_id"`
	CampaignID        string  `json:"campaign_id"`
	RequisitionKey    string  `json:"requisition_key"`
	CanonicalURL      string  `json:"canonical_url"`
	Company           string  `json:"company"`
	Title             string  `json:"title"`
	Source            string  `json:"source"`
	SourceRevision    string  `json:"source_revision"`
	Location          string  `json:"location"`
	Description       string  `json:"description,omitempty"`
	State             string  `json:"state"`
	StateVersion      int     `json:"state_version"`
	RankScore         float64 `json:"rank_score"`
	SelectedResumeID  string  `json:"selected_resume_id,omitempty"`
	StrongestEvidence string  `json:"strongest_evidence,omitempty"`
	BiggestGap        string  `json:"biggest_gap,omitempty"`
	Notes             string  `json:"notes,omitempty"`
}

func (s *Store) GetJob(jobID string) (JobRow, error) {
	var j JobRow
	err := s.DB.QueryRow(`SELECT id, applicant_id, campaign_id, requisition_key, canonical_url, company, title, source, source_revision, location, description, state, state_version, rank_score, selected_resume_id, strongest_evidence, biggest_gap, notes
		FROM workflow_jobs WHERE id = ? AND applicant_id = ?`, jobID, s.Config.Applicant.ID).
		Scan(&j.ID, &j.ApplicantID, &j.CampaignID, &j.RequisitionKey, &j.CanonicalURL, &j.Company, &j.Title, &j.Source, &j.SourceRevision, &j.Location, &j.Description, &j.State, &j.StateVersion, &j.RankScore, &j.SelectedResumeID, &j.StrongestEvidence, &j.BiggestGap, &j.Notes)
	return j, err
}

func (s *Store) ListJobs(states ...string) ([]JobRow, error) {
	query := `SELECT id, applicant_id, campaign_id, requisition_key, canonical_url, company, title, source, source_revision, location, '', state, state_version, rank_score, selected_resume_id, strongest_evidence, biggest_gap, notes
		FROM workflow_jobs WHERE applicant_id = ?`
	args := []any{s.Config.Applicant.ID}
	if len(states) > 0 {
		ph := make([]string, len(states))
		for i, st := range states {
			ph[i] = "?"
			args = append(args, st)
		}
		query += ` AND state IN (` + strings.Join(ph, ",") + `)`
	}
	query += ` ORDER BY rank_score DESC, updated_at ASC`
	rows, err := s.DB.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []JobRow
	for rows.Next() {
		var j JobRow
		if err := rows.Scan(&j.ID, &j.ApplicantID, &j.CampaignID, &j.RequisitionKey, &j.CanonicalURL, &j.Company, &j.Title, &j.Source, &j.SourceRevision, &j.Location, &j.Description, &j.State, &j.StateVersion, &j.RankScore, &j.SelectedResumeID, &j.StrongestEvidence, &j.BiggestGap, &j.Notes); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, nil
}

func (s *Store) TransitionJob(jobID string, expectedVersion int, newState, note string) error {
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := s.DB.Exec(`UPDATE workflow_jobs SET state = ?, state_version = state_version + 1, notes = CASE WHEN ? != '' THEN ? ELSE notes END, updated_at = ?
		WHERE id = ? AND applicant_id = ? AND state_version = ?`,
		newState, note, note, now, jobID, s.Config.Applicant.ID, expectedVersion)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return ErrStaleStateVersion
	}
	return nil
}

// WorkItem is the minimal checkpointed task handed to an interactive agent.
type WorkItem struct {
	ID                   string   `json:"id"`
	ApplicantID          string   `json:"applicant_id"`
	CampaignID           string   `json:"campaign_id"`
	JobID                string   `json:"job_id"`
	Stage                string   `json:"stage"`
	SourceRevision       string   `json:"source_revision"`
	ExpectedStateVersion int      `json:"expected_state_version"`
	Company              string   `json:"company"`
	Title                string   `json:"title"`
	AllowedEvidenceIDs   []string `json:"allowed_evidence_ids,omitempty"`
}

type WorkResponse struct {
	ApplicantID          string            `json:"applicant_id"`
	JobID                string            `json:"job_id"`
	ExpectedStateVersion int               `json:"expected_state_version"`
	DraftAnswers         map[string]string `json:"draft_answers,omitempty"`
	CitedEvidenceIDs     []string          `json:"cited_evidence_ids,omitempty"`
	Summary              string            `json:"summary,omitempty"`
}

func (s *Store) WorkNext(stage string, snap *evidence.SourceSnapshot) (*WorkItem, error) {
	if stage == "" {
		stage = "draft_answers"
	}
	jobs, err := s.ListJobs(StateQualified)
	if err != nil {
		return nil, err
	}
	if len(jobs) == 0 {
		return nil, nil
	}
	j := jobs[0]
	var ids []string
	if snap != nil {
		for id := range snap.Items {
			ids = append(ids, id)
		}
	}
	itemID := fmt.Sprintf("wi-%s-%d", j.ID, j.StateVersion)
	item := &WorkItem{
		ID:                   itemID,
		ApplicantID:          s.Config.Applicant.ID,
		CampaignID:           j.CampaignID,
		JobID:                j.ID,
		Stage:                stage,
		SourceRevision:       j.SourceRevision,
		ExpectedStateVersion: j.StateVersion,
		Company:              j.Company,
		Title:                j.Title,
		AllowedEvidenceIDs:   ids,
	}
	payload, _ := json.Marshal(item)
	now := time.Now().UTC().Format(time.RFC3339)
	_, err = s.DB.Exec(`INSERT OR REPLACE INTO work_items
		(id, applicant_id, campaign_id, job_id, stage, source_revision, expected_state_version, payload_json, status, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?, ?)`,
		itemID, item.ApplicantID, item.CampaignID, item.JobID, item.Stage, item.SourceRevision, item.ExpectedStateVersion, string(payload), now, now)
	return item, err
}

func (s *Store) WorkSubmit(itemID string, rawResp []byte, snap *evidence.SourceSnapshot) error {
	// Reject forbidden policy/approval override keys before strict decode.
	var probe map[string]any
	if err := json.Unmarshal(rawResp, &probe); err != nil {
		return fmt.Errorf("malformed work response JSON: %w", err)
	}
	for _, forbidden := range []string{"approved", "verdict", "hard_filter", "confirmed", "state", "submit", "prefill_approved"} {
		if _, bad := probe[forbidden]; bad {
			return fmt.Errorf("%w: forbidden key %q", ErrPolicyOverride, forbidden)
		}
	}
	var resp WorkResponse
	dec := json.NewDecoder(bytes.NewReader(rawResp))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&resp); err != nil {
		return fmt.Errorf("invalid work response schema: %w", err)
	}
	if resp.ApplicantID != s.Config.Applicant.ID {
		return ErrApplicantMismatch
	}
	job, err := s.GetJob(resp.JobID)
	if err != nil {
		return err
	}
	if resp.ExpectedStateVersion != job.StateVersion {
		return fmt.Errorf("%w: got %d, want %d", ErrStaleStateVersion, resp.ExpectedStateVersion, job.StateVersion)
	}
	var allText strings.Builder
	allText.WriteString(resp.Summary)
	for _, v := range resp.DraftAnswers {
		allText.WriteString("\n" + v)
	}
	if errs := evidence.ValidateDraftClaims(allText.String(), resp.CitedEvidenceIDs, snap); len(errs) > 0 {
		return fmt.Errorf("draft validation failed: %s", strings.Join(errs, "; "))
	}
	now := time.Now().UTC().Format(time.RFC3339)
	_, err = s.DB.Exec(`UPDATE work_items SET response_json = ?, status = 'completed', updated_at = ? WHERE id = ? AND applicant_id = ?`,
		string(rawResp), now, itemID, s.Config.Applicant.ID)
	return err
}

func (s *Store) ConfirmOutcome(jobID, outcome, note string) error {
	job, err := s.GetJob(jobID)
	if err != nil {
		return err
	}
	switch outcome {
	case StateConfirmed, StateSubmissionUnconfirmed, StateExpired, StateNeedsHuman:
	default:
		return fmt.Errorf("unsupported outcome state %q", outcome)
	}
	return s.TransitionJob(jobID, job.StateVersion, outcome, note)
}

func (s *Store) FunnelCounts() (map[string]int, error) {
	return workspace.QueryFunnelCounts(s.DB, s.Config.Applicant.ID)
}
