package workflow

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/howlcipher/Career_Agent_Core/pkg/answers"
	"github.com/howlcipher/Career_Agent_Core/pkg/evidence"
	"github.com/howlcipher/Career_Agent_Core/pkg/security"
	"github.com/howlcipher/Career_Agent_Core/pkg/workspace"
)

type FormFieldSpec struct {
	Key         string   `json:"key"`
	Label       string   `json:"label"`
	ControlType string   `json:"control_type"`
	Options     []string `json:"options,omitempty"`
	Required    bool     `json:"required"`
	MaxLength   int      `json:"max_length,omitempty"`
}

type QuestionDecision struct {
	GroupKey    string   `json:"group_key"`
	JobID       string   `json:"job_id"`
	FieldKey    string   `json:"field_key"`
	Label       string   `json:"label"`
	Required    bool     `json:"required"`
	Sensitivity string   `json:"sensitivity"`
	Status      string   `json:"status"` // approved_reusable, needs_human, unresolved
	Answer      string   `json:"answer,omitempty"`
	Suggested   string   `json:"suggested,omitempty"`
	Options     []string `json:"options,omitempty"`
}

type Packet struct {
	JobID            string             `json:"job_id"`
	ApplicantID      string             `json:"applicant_id"`
	CampaignID       string             `json:"campaign_id"`
	Company          string             `json:"company"`
	Title            string             `json:"title"`
	DestinationURL   string             `json:"destination_url"`
	StateVersion     int                `json:"state_version"`
	SourceRevision   string             `json:"source_revision"`
	ResumeID         string             `json:"resume_id"`
	ResumePath       string             `json:"resume_path"`
	ResumeSHA256     string             `json:"resume_sha256"`
	Tailored         bool               `json:"tailored"`
	TailorDisclosure string             `json:"tailor_disclosure"`
	SelectionReason  string             `json:"selection_reason"`
	ApprovedAnswers  map[string]string  `json:"approved_answers"`
	Questions        []QuestionDecision `json:"questions"`
	QuarantineFlags  int                `json:"quarantine_flags"`
	ValidationErrors []string           `json:"validation_errors,omitempty"`
	BuiltAt          string             `json:"built_at"`
}

func (s *Store) BuildPacket(jobID string, fields []FormFieldSpec, postingPolicyText string, draftAnswers map[string]string, snap *evidence.SourceSnapshot) (*Packet, error) {
	job, err := s.GetJob(jobID)
	if err != nil {
		return nil, err
	}
	switch job.State {
	case StateRejected, StateNeedsVerification, StateExpired, StateSubmissionUnconfirmed, StateConfirmed:
		return nil, fmt.Errorf("cannot build packet for job %s in state %s", jobID, job.State)
	}

	// Treat posting and form prose as untrusted data.
	quarantineFlags := 0
	if postingPolicyText != "" || job.Description != "" {
		ql := security.NewQuarantineLayer()
		if err := ql.CheckPayload(job.Description + "\n" + postingPolicyText); err != nil {
			quarantineFlags++
		}
	}

	// Choose strongest approved resume variant or single ordinary resume.
	var selID, selPath, selReason, selSHA, disclosure string
	tailored := false
	if snap != nil && len(snap.Variants) > 0 {
		v, reason, err := evidence.SelectVariant(snap, job.Title, job.Description)
		if err != nil {
			return nil, err
		}
		selID, selReason = v.ID, reason
		tr, err := evidence.StageTailoredPDF(
			snap, v, s.Paths.StagingDir, filepath.Join(s.Paths.ArtifactsDir, jobID),
			jobID, s.Config.Execution.DocumentHandling.AllowIsolatedTailoring, findTailorScript(s.Config),
		)
		if err != nil {
			return nil, err
		}
		selPath, selSHA, tailored, disclosure = tr.Path, tr.SHA256, tr.Tailored, tr.Disclosure
	} else {
		selID, selPath, selReason, selSHA, err = selectConfiguredResume(s.Config.Applicant.Resumes, job.Title, job.Description)
		if err != nil {
			return nil, err
		}
		disclosure = "Using verified original resume; no tailoring was performed."
	}

	var valErrs []string
	if txt, err := workspace.ExtractResumeText(selPath); err != nil || len(strings.TrimSpace(txt)) == 0 {
		valErrs = append(valErrs, "selected resume PDF/text is unreadable or empty")
	} else {
		valErrs = append(valErrs, evidence.ValidateDraftClaims(txt, nil, nil)...)
	}
	if strings.TrimSpace(s.Config.Applicant.Identity.FullName) == "" || strings.TrimSpace(s.Config.Applicant.Identity.Email) == "" {
		valErrs = append(valErrs, "applicant identity incomplete")
	}

	approved := map[string]string{}
	var qDecisions []QuestionDecision
	for _, f := range fields {
		sens := answers.Classify(answers.Question{
			Key:         f.Key,
			Prompt:      f.Label,
			ControlType: f.ControlType,
			Options:     f.Options,
			Required:    f.Required,
			Company:     job.Company,
		})
		groupKey := answers.QuestionKey(f.Label)
		d := QuestionDecision{
			GroupKey:    groupKey,
			JobID:       jobID,
			FieldKey:    f.Key,
			Label:       f.Label,
			Required:    f.Required,
			Sensitivity: string(sens),
			Options:     f.Options,
			Status:      "unresolved",
		}
		if sens == answers.Sensitive || isAlwaysHumanField(f.Label) {
			d.Status = "needs_human"
			if sugg, ok := draftAnswers[f.Key]; ok {
				d.Suggested = sugg
			}
		} else if val, ok := lookupReusableAnswer(s.Config.Applicant.ReusableAnswers, f.Key, f.Label); ok {
			d.Status = "approved_reusable"
			d.Answer = val
			approved[f.Key] = val
		} else if sugg, ok := draftAnswers[f.Key]; ok {
			// Suggested values remain strictly separate from approved autofill.
			if f.MaxLength > 0 && len(sugg) > f.MaxLength {
				valErrs = append(valErrs, fmt.Sprintf("draft for %q exceeds max_length %d", f.Label, f.MaxLength))
			}
			valErrs = append(valErrs, evidence.ValidateDraftClaims(sugg, nil, snap)...)
			d.Suggested = sugg
		}
		qDecisions = append(qDecisions, d)
	}

	rev := job.SourceRevision
	if snap != nil && snap.Revision != "" {
		rev = snap.Revision
	}
	pkt := &Packet{
		JobID:            jobID,
		ApplicantID:      s.Config.Applicant.ID,
		CampaignID:       job.CampaignID,
		Company:          job.Company,
		Title:            job.Title,
		DestinationURL:   job.CanonicalURL,
		StateVersion:     job.StateVersion + 1,
		SourceRevision:   rev,
		ResumeID:         selID,
		ResumePath:       selPath,
		ResumeSHA256:     selSHA,
		Tailored:         tailored,
		TailorDisclosure: disclosure,
		SelectionReason:  selReason,
		ApprovedAnswers:  approved,
		Questions:        qDecisions,
		QuarantineFlags:  quarantineFlags,
		ValidationErrors: valErrs,
		BuiltAt:          time.Now().UTC().Format(time.RFC3339),
	}
	pktBytes, _ := json.Marshal(pkt)
	errBytes, _ := json.Marshal(valErrs)
	now := pkt.BuiltAt
	_, err = s.DB.Exec(`INSERT OR REPLACE INTO application_packets
		(job_id, applicant_id, campaign_id, state_version, source_revision, resume_id, resume_path, resume_sha256, tailored, tailor_disclosure, packet_json, validation_errors_json, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		pkt.JobID, pkt.ApplicantID, pkt.CampaignID, pkt.StateVersion, pkt.SourceRevision,
		pkt.ResumeID, pkt.ResumePath, pkt.ResumeSHA256, boolToInt(pkt.Tailored), pkt.TailorDisclosure,
		string(pktBytes), string(errBytes), now)
	if err != nil {
		return nil, err
	}
	if err := s.TransitionJob(jobID, job.StateVersion, StatePrepared, ""); err != nil {
		return nil, err
	}
	_, _ = s.DB.Exec(`UPDATE workflow_jobs SET selected_resume_id = ? WHERE id = ?`, selID, jobID)
	return pkt, nil
}

func (s *Store) LoadPacket(jobID string) (*Packet, error) {
	var raw string
	err := s.DB.QueryRow(`SELECT packet_json FROM application_packets WHERE job_id = ? AND applicant_id = ?`, jobID, s.Config.Applicant.ID).Scan(&raw)
	if err != nil {
		return nil, err
	}
	var p Packet
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// GroupUnresolvedQuestions consolidates equivalent unresolved questions across
// multiple packets so the applicant answers each distinct decision once.
func (s *Store) GroupUnresolvedQuestions(jobIDs []string) (map[string][]QuestionDecision, error) {
	groups := map[string][]QuestionDecision{}
	for _, id := range jobIDs {
		pkt, err := s.LoadPacket(id)
		if err != nil {
			continue
		}
		for _, q := range pkt.Questions {
			if q.Status == "approved_reusable" {
				continue
			}
			groups[q.GroupKey] = append(groups[q.GroupKey], q)
		}
	}
	return groups, nil
}

func selectConfiguredResume(resumes []workspace.ResumeAsset, title, desc string) (id, path, reason, sha string, err error) {
	var variants []evidence.VariantSpec
	for _, r := range resumes {
		if r.AliasOf != "" {
			continue
		}
		variants = append(variants, evidence.VariantSpec{
			ID: r.ID, Label: r.Label, Audience: r.Audience,
			FullPath: r.Path, Primary: r.Primary, Keywords: r.Keywords,
		})
	}
	if len(variants) == 0 {
		return "", "", "", "", errors.New("no non-alias resume configured")
	}
	sel, reason, err := evidence.SelectVariant(&evidence.SourceSnapshot{Variants: variants}, title, desc)
	if err != nil {
		return "", "", "", "", err
	}
	sha, err = evidence.FileSHA256(sel.FullPath)
	if err != nil {
		return "", "", "", "", fmt.Errorf("selected resume unreadable: %w", err)
	}
	return sel.ID, sel.FullPath, reason, sha, nil
}

func findTailorScript(cfg *workspace.Config) string {
	for _, src := range cfg.EvidenceSources {
		if src.TailorScript != "" {
			if _, err := os.Stat(src.TailorScript); err == nil {
				return src.TailorScript
			}
		}
	}
	return ""
}

func lookupReusableAnswer(answersMap map[string]string, key, label string) (string, bool) {
	return answers.LookupReusableAnswer(answersMap, key, label)
}

func isAlwaysHumanField(label string) bool {
	l := strings.ToLower(label)
	for _, tok := range []string{"signature", "attest", "certify", "consent", "gender", "race", "ethnicity", "veteran", "disability", "sexual orientation", "desired salary", "salary expectation", "compensation expectation", "verification code", "one-time", "password", "captcha"} {
		if strings.Contains(l, tok) {
			return true
		}
	}
	return false
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
