package workflow

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/howlcipher/Career_Agent_Core/pkg/evidence"
)

var (
	ErrApprovalRequired    = errors.New("explicit batch prefill approval is required before transmitting personal data")
	ErrApprovalInvalidated = errors.New("prefill approval invalidated due to material change in job, document, destination, or answers")
)

type ApprovalItem struct {
	JobID          string            `json:"job_id"`
	Company        string            `json:"company"`
	Title          string            `json:"title"`
	DestinationURL string            `json:"destination_url"`
	ResumeID       string            `json:"resume_id"`
	ResumeSHA256   string            `json:"resume_sha256"`
	SourceRevision string            `json:"source_revision"`
	Answers        map[string]string `json:"answers"`
}

type BatchApproval struct {
	ApprovalID       string                        `json:"approval_id"`
	ApplicantID      string                        `json:"applicant_id"`
	Digest           string                        `json:"digest"`
	Items            []ApprovalItem                `json:"items"`
	GroupedQuestions map[string][]QuestionDecision `json:"grouped_questions,omitempty"`
	Status           string                        `json:"status"` // pending, approved, invalidated
	ApprovedAt       string                        `json:"approved_at,omitempty"`
}

func computeApprovalDigest(applicantID string, items []ApprovalItem) string {
	sorted := append([]ApprovalItem(nil), items...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].JobID < sorted[j].JobID })
	payload := struct {
		ApplicantID string         `json:"applicant_id"`
		Items       []ApprovalItem `json:"items"`
	}{ApplicantID: applicantID, Items: sorted}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (s *Store) PrepareApprovalBatch(jobIDs []string) (*BatchApproval, error) {
	if len(jobIDs) == 0 {
		return nil, errors.New("no jobs supplied for approval batch")
	}
	var items []ApprovalItem
	for _, id := range jobIDs {
		pkt, err := s.LoadPacket(id)
		if err != nil {
			return nil, fmt.Errorf("load packet %s: %w", id, err)
		}
		if len(pkt.ValidationErrors) > 0 {
			return nil, fmt.Errorf("packet %s has validation errors: %v", id, pkt.ValidationErrors)
		}
		items = append(items, ApprovalItem{
			JobID:          pkt.JobID,
			Company:        pkt.Company,
			Title:          pkt.Title,
			DestinationURL: pkt.DestinationURL,
			ResumeID:       pkt.ResumeID,
			ResumeSHA256:   pkt.ResumeSHA256,
			SourceRevision: pkt.SourceRevision,
			Answers:        pkt.ApprovedAnswers,
		})
	}
	groups, _ := s.GroupUnresolvedQuestions(jobIDs)
	digest := computeApprovalDigest(s.Config.Applicant.ID, items)
	batch := &BatchApproval{
		ApprovalID:       "apr-" + digest[:12],
		ApplicantID:      s.Config.Applicant.ID,
		Digest:           digest,
		Items:            items,
		GroupedQuestions: groups,
		Status:           "pending",
	}
	for _, id := range jobIDs {
		if j, err := s.GetJob(id); err == nil && j.State == StatePrepared {
			_ = s.TransitionJob(id, j.StateVersion, StateAwaitingPrefillApproval, "")
		}
	}
	return batch, nil
}

// GrantBatchApproval records explicit applicant authorization bound to the exact
// enumerated employers, destinations, documents, and answers.
func (s *Store) GrantBatchApproval(batch *BatchApproval, explicitGrant bool) error {
	if !explicitGrant {
		return ErrApprovalRequired
	}
	if batch == nil || batch.ApplicantID != s.Config.Applicant.ID {
		return ErrApplicantMismatch
	}
	recomputed := computeApprovalDigest(batch.ApplicantID, batch.Items)
	if recomputed != batch.Digest {
		return ErrApprovalInvalidated
	}
	batch.Status = "approved"
	batch.ApprovedAt = time.Now().UTC().Format(time.RFC3339)
	raw, _ := json.Marshal(batch)
	_, err := s.DB.Exec(`INSERT OR REPLACE INTO prefill_approvals (approval_id, applicant_id, digest, contents_json, status, approved_at, invalidated_reason)
		VALUES (?, ?, ?, ?, 'approved', ?, '')`, batch.ApprovalID, batch.ApplicantID, batch.Digest, string(raw), batch.ApprovedAt)
	return err
}

// VerifyApprovalForPrefill checks live packet, file SHA-256, destination URL,
// and answers against the bound approval digest, invalidating on any change.
func (s *Store) VerifyApprovalForPrefill(approvalID, jobID string) (*Packet, error) {
	var raw, status, storedDigest string
	err := s.DB.QueryRow(`SELECT contents_json, status, digest FROM prefill_approvals WHERE approval_id = ? AND applicant_id = ?`,
		approvalID, s.Config.Applicant.ID).Scan(&raw, &status, &storedDigest)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrApprovalRequired, err)
	}
	if status != "approved" {
		return nil, ErrApprovalInvalidated
	}
	var batch BatchApproval
	if err := json.Unmarshal([]byte(raw), &batch); err != nil {
		return nil, err
	}
	liveItems := make([]ApprovalItem, 0, len(batch.Items))
	var targetPkt *Packet
	for _, item := range batch.Items {
		pkt, err := s.LoadPacket(item.JobID)
		if err != nil {
			s.invalidateApproval(approvalID, "packet missing for "+item.JobID)
			return nil, ErrApprovalInvalidated
		}
		liveSHA, err := evidence.FileSHA256(pkt.ResumePath)
		if err != nil || liveSHA != item.ResumeSHA256 {
			s.invalidateApproval(approvalID, "resume content changed for "+item.JobID)
			return nil, ErrApprovalInvalidated
		}
		job, err := s.GetJob(item.JobID)
		if err != nil || job.CanonicalURL != item.DestinationURL {
			s.invalidateApproval(approvalID, "destination URL changed for "+item.JobID)
			return nil, ErrApprovalInvalidated
		}
		liveItems = append(liveItems, ApprovalItem{
			JobID:          pkt.JobID,
			Company:        pkt.Company,
			Title:          pkt.Title,
			DestinationURL: job.CanonicalURL,
			ResumeID:       pkt.ResumeID,
			ResumeSHA256:   liveSHA,
			SourceRevision: pkt.SourceRevision,
			Answers:        pkt.ApprovedAnswers,
		})
		if item.JobID == jobID {
			targetPkt = pkt
		}
	}
	if computeApprovalDigest(batch.ApplicantID, liveItems) != storedDigest {
		s.invalidateApproval(approvalID, "bound contents digest mismatch")
		return nil, ErrApprovalInvalidated
	}
	if targetPkt == nil {
		return nil, fmt.Errorf("job %s is not enumerated in approval %s", jobID, approvalID)
	}
	return targetPkt, nil
}

func (s *Store) invalidateApproval(approvalID, reason string) {
	_, _ = s.DB.Exec(`UPDATE prefill_approvals SET status = 'invalidated', invalidated_reason = ? WHERE approval_id = ?`, reason, approvalID)
}
