package workspace

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/howlcipher/Career_Agent_Core/pkg/parser"
	"github.com/howlcipher/Career_Agent_Core/pkg/security"
	"github.com/howlcipher/Career_Agent_Core/pkg/storage"
	_ "modernc.org/sqlite"
)

var (
	emailExtractRe = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	phoneExtractRe = regexp.MustCompile(`(?:\+?1[-.\s]?)?(?:\(?\d{3}\)?[-.\s])\d{3}[-.\s]\d{4}`)
	urlExtractRe   = regexp.MustCompile(`https?://[^\s,)>"]+`)
)

// OptionalIntegrationStatus reports availability of optional sibling CLIs
// without requiring them.
func OptionalIntegrationStatus() map[string]string {
	out := map[string]string{}
	for _, tool := range []string{"howlwriter", "howlproof", "howlplane"} {
		if _, err := exec.LookPath(tool); err == nil {
			out[tool] = "available_optional"
		} else {
			out[tool] = "unavailable"
		}
	}
	return out
}

// ExtractResumeText extracts text from a PDF (preferring pdftotext when
// installed, falling back to ledongthuc/pdf) or a plain-text/Markdown file.
func ExtractResumeText(path string) (string, error) {
	if strings.EqualFold(filepath.Ext(path), ".pdf") {
		if bin, err := exec.LookPath("pdftotext"); err == nil {
			out, runErr := exec.Command(bin, "-layout", path, "-").Output()
			if runErr == nil && len(strings.TrimSpace(string(out))) > 0 {
				return string(out), nil
			}
		}
	}
	return parser.ExtractDocumentText(path)
}

// InitFromResume creates an isolated applicant directory, initializes SQLite
// tables, imports ONLY directly observed facts from the supplied resume file,
// and writes config.yaml requiring explicit confirmation before execution.
func InitFromResume(dataRoot, applicantID, resumePath, campaignName string, confirm bool) (*Config, []ExtractedFact, error) {
	paths, err := PathsFor(dataRoot, applicantID)
	if err != nil {
		return nil, nil, err
	}
	if err := EnsureLayout(paths); err != nil {
		return nil, nil, err
	}
	if campaignName == "" {
		campaignName = "default"
	}

	cfg := BlankTemplate()
	cfg.Applicant.ID = applicantID
	cfg.Applicant.Confirmed = confirm
	cfg.Applicant.Identity.FullName = ""
	cfg.Applicant.Identity.Email = ""
	cfg.ActiveCampaign = campaignName
	camp := cfg.Campaigns["default"]
	delete(cfg.Campaigns, "default")
	cfg.Campaigns[campaignName] = camp

	var facts []ExtractedFact
	if strings.TrimSpace(resumePath) != "" {
		absResume, err := filepath.Abs(resumePath)
		if err != nil {
			return nil, nil, err
		}
		if _, err := os.Stat(absResume); err != nil {
			return nil, nil, fmt.Errorf("resume file unreadable: %w", err)
		}
		cfg.Applicant.Resumes = []ResumeAsset{{
			ID:      "primary",
			Path:    absResume,
			Label:   filepath.Base(absResume),
			Primary: true,
		}}
		if text, err := ExtractResumeText(absResume); err == nil {
			facts = extractObservedFacts(text, absResume)
			applyExtractedFacts(&cfg, facts)
		} else {
			facts = append(facts, ExtractedFact{
				Field:  "extraction_warning",
				Value:  "Could not extract text automatically; enter applicant identity manually before confirming.",
				Source: absResume,
			})
		}
	} else {
		cfg.Applicant.Resumes = nil
	}

	if err := SaveConfig(paths.ConfigPath, &cfg); err != nil {
		return nil, nil, err
	}
	db, err := OpenApplicantDB(paths)
	if err != nil {
		return nil, nil, err
	}
	_ = db.Close()
	return &cfg, facts, nil
}

func extractObservedFacts(text, source string) []ExtractedFact {
	var facts []ExtractedFact
	lines := strings.Split(text, "\n")
	seenName := false
	seenEmail := false
	seenPhone := false
	for idx, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if !seenName && idx < 6 && !strings.Contains(line, "@") && len(line) <= 64 && len(strings.Fields(line)) >= 2 && len(strings.Fields(line)) <= 4 {
			facts = append(facts, ExtractedFact{Field: "full_name", Value: line, Source: source, Line: idx + 1})
			seenName = true
		}
		if !seenEmail {
			if m := emailExtractRe.FindString(line); m != "" {
				facts = append(facts, ExtractedFact{Field: "email", Value: m, Source: source, Line: idx + 1})
				seenEmail = true
			}
		}
		if !seenPhone {
			if m := phoneExtractRe.FindString(line); m != "" {
				facts = append(facts, ExtractedFact{Field: "phone", Value: strings.TrimSpace(m), Source: source, Line: idx + 1})
				seenPhone = true
			}
		}
		for _, u := range urlExtractRe.FindAllString(line, -1) {
			lu := strings.ToLower(u)
			if strings.Contains(lu, "linkedin.com/") {
				facts = append(facts, ExtractedFact{Field: "links.linkedin", Value: u, Source: source, Line: idx + 1})
			} else if strings.Contains(lu, "github.com/") {
				facts = append(facts, ExtractedFact{Field: "links.github", Value: u, Source: source, Line: idx + 1})
			}
		}
	}
	return facts
}

func applyExtractedFacts(cfg *Config, facts []ExtractedFact) {
	for _, f := range facts {
		switch f.Field {
		case "full_name":
			cfg.Applicant.Identity.FullName = f.Value
			parts := strings.Fields(f.Value)
			if len(parts) >= 2 {
				cfg.Applicant.Identity.FirstName = parts[0]
				cfg.Applicant.Identity.LastName = strings.Join(parts[1:], " ")
			}
		case "email":
			cfg.Applicant.Identity.Email = f.Value
		case "phone":
			cfg.Applicant.Identity.Phone = f.Value
		case "links.linkedin":
			cfg.Applicant.Links["linkedin"] = f.Value
		case "links.github":
			cfg.Applicant.Links["github"] = f.Value
		}
	}
}

// OpenApplicantDB opens an isolated per-applicant SQLite handle (never sharing
// package-global storage.db) with private permissions and workflow schema.
func OpenApplicantDB(paths ApplicantPaths) (*sql.DB, error) {
	if err := EnsureLayout(paths); err != nil {
		return nil, err
	}
	conn, err := sql.Open("sqlite", storage.DSN(paths.DBPath))
	if err != nil {
		return nil, fmt.Errorf("open applicant database: %w", err)
	}
	conn.SetMaxOpenConns(4)
	if err := EnsureWorkflowSchema(conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := security.SecurePrivateFile(paths.DBPath); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

// applicant's SQLite database. Idempotent across restarts and upgrades.
func EnsureWorkflowSchema(conn *sql.DB) error {
	if conn == nil {
		return errors.New("database not initialized")
	}
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS workflow_jobs (
			id TEXT PRIMARY KEY,
			applicant_id TEXT NOT NULL,
			campaign_id TEXT NOT NULL,
			requisition_key TEXT NOT NULL,
			canonical_url TEXT NOT NULL,
			company TEXT NOT NULL,
			title TEXT NOT NULL,
			source TEXT NOT NULL,
			source_url TEXT NOT NULL,
			source_revision TEXT NOT NULL DEFAULT '',
			discovered_at TEXT NOT NULL,
			posted_at TEXT NOT NULL DEFAULT '',
			location TEXT NOT NULL DEFAULT '',
			description TEXT NOT NULL DEFAULT '',
			raw_json TEXT NOT NULL DEFAULT '{}',
			state TEXT NOT NULL,
			state_version INTEGER NOT NULL DEFAULT 1,
			rank_score REAL NOT NULL DEFAULT 0,
			selected_resume_id TEXT NOT NULL DEFAULT '',
			strongest_evidence TEXT NOT NULL DEFAULT '',
			biggest_gap TEXT NOT NULL DEFAULT '',
			notes TEXT NOT NULL DEFAULT '',
			updated_at TEXT NOT NULL,
			UNIQUE(applicant_id, requisition_key)
		)`,
		`CREATE TABLE IF NOT EXISTS eligibility_audit (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			applicant_id TEXT NOT NULL,
			job_id TEXT NOT NULL,
			rule TEXT NOT NULL,
			posting_text TEXT NOT NULL,
			source TEXT NOT NULL,
			observed_at TEXT NOT NULL,
			outcome TEXT NOT NULL,
			reason TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS work_items (
			id TEXT PRIMARY KEY,
			applicant_id TEXT NOT NULL,
			campaign_id TEXT NOT NULL,
			job_id TEXT NOT NULL,
			stage TEXT NOT NULL,
			source_revision TEXT NOT NULL,
			expected_state_version INTEGER NOT NULL,
			payload_json TEXT NOT NULL,
			response_json TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS application_packets (
			job_id TEXT PRIMARY KEY,
			applicant_id TEXT NOT NULL,
			campaign_id TEXT NOT NULL,
			state_version INTEGER NOT NULL,
			source_revision TEXT NOT NULL,
			resume_id TEXT NOT NULL,
			resume_path TEXT NOT NULL,
			resume_sha256 TEXT NOT NULL,
			tailored INTEGER NOT NULL DEFAULT 0,
			tailor_disclosure TEXT NOT NULL DEFAULT '',
			packet_json TEXT NOT NULL,
			validation_errors_json TEXT NOT NULL DEFAULT '[]',
			updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS prefill_approvals (
			approval_id TEXT PRIMARY KEY,
			applicant_id TEXT NOT NULL,
			digest TEXT NOT NULL,
			contents_json TEXT NOT NULL,
			status TEXT NOT NULL,
			approved_at TEXT NOT NULL,
			invalidated_reason TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE TABLE IF NOT EXISTS campaign_runs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			applicant_id TEXT NOT NULL,
			campaign_id TEXT NOT NULL,
			started_at TEXT NOT NULL,
			finished_at TEXT NOT NULL DEFAULT '',
			summary_json TEXT NOT NULL DEFAULT '{}'
		)`,
		`CREATE TABLE IF NOT EXISTS source_revisions (
			source_id TEXT PRIMARY KEY,
			applicant_id TEXT NOT NULL,
			revision TEXT NOT NULL,
			recorded_at TEXT NOT NULL
		)`,
	}
	for _, stmt := range stmts {
		if _, err := conn.Exec(stmt); err != nil {
			return fmt.Errorf("ensure workflow schema: %w", err)
		}
	}
	return nil
}

// LegacyMigrationFiles lists files scanned in a legacy checkout without ever
// modifying or deleting them.
var legacyMigrationFiles = []string{
	"pii.yaml",
	"profile.yaml",
	"applications.db",
	"master_resume.pdf",
	"master_cover_letter.txt",
	"applications/operator_settings.yaml",
}

// PreviewLegacyMigration inspects a legacy checkout without writing anything.
func PreviewLegacyMigration(legacyDir, dataRoot, applicantID string) (LegacyPreview, error) {
	paths, err := PathsFor(dataRoot, applicantID)
	if err != nil {
		return LegacyPreview{}, err
	}
	absLegacy, err := filepath.Abs(legacyDir)
	if err != nil {
		return LegacyPreview{}, err
	}
	var found []string
	for _, rel := range legacyMigrationFiles {
		if info, err := os.Lstat(filepath.Join(absLegacy, rel)); err == nil && info.Mode().IsRegular() {
			found = append(found, rel)
		}
	}
	return LegacyPreview{
		SourceDir:   absLegacy,
		TargetRoot:  paths.Root,
		ApplicantID: applicantID,
		FoundFiles:  found,
		DryRun:      true,
	}, nil
}

// ApplyLegacyMigration backs up any existing target applicant files, copies
// legacy artifacts into the target applicant's isolated backups/legacy_import
// staging directory (never overwriting originals or source checkout files).
func ApplyLegacyMigration(legacyDir, dataRoot, applicantID string, confirm bool) (LegacyPreview, error) {
	preview, err := PreviewLegacyMigration(legacyDir, dataRoot, applicantID)
	if err != nil {
		return preview, err
	}
	if !confirm {
		return preview, errors.New("legacy migration requires explicit --confirm and --to-applicant")
	}
	paths, err := PathsFor(dataRoot, applicantID)
	if err != nil {
		return preview, err
	}
	if err := EnsureLayout(paths); err != nil {
		return preview, err
	}
	stamp := time.Now().UTC().Format("20060102T150405Z")
	backupDir := filepath.Join(paths.BackupsDir, "pre-migration-"+stamp)
	if err := os.MkdirAll(backupDir, security.PrivateDirMode); err != nil {
		return preview, err
	}
	for _, existing := range []string{paths.ConfigPath, paths.DBPath} {
		if _, err := os.Stat(existing); err == nil {
			_ = copyPrivateFile(existing, filepath.Join(backupDir, filepath.Base(existing)))
		}
	}
	importDir := filepath.Join(paths.BackupsDir, "legacy-import-"+stamp)
	for _, rel := range preview.FoundFiles {
		src := filepath.Join(preview.SourceDir, rel)
		dst := filepath.Join(importDir, rel)
		if err := copyPrivateFile(src, dst); err != nil {
			return preview, fmt.Errorf("copy legacy %s: %w", rel, err)
		}
		preview.CopiedFiles = append(preview.CopiedFiles, rel)
	}
	preview.BackupDir = backupDir
	preview.DryRun = false
	return preview, nil
}

func copyPrivateFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), security.PrivateDirMode); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, security.PrivateFileMode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// QueryFunnelCounts returns workflow job counts grouped by state for one applicant.
func QueryFunnelCounts(conn *sql.DB, applicantID string) (map[string]int, error) {
	counts := map[string]int{}
	rows, err := conn.Query(`SELECT state, COUNT(*) FROM workflow_jobs WHERE applicant_id = ? GROUP BY state`, applicantID)
	if err != nil {
		return counts, err
	}
	defer rows.Close()
	for rows.Next() {
		var st string
		var n int
		if err := rows.Scan(&st, &n); err == nil {
			counts[st] = n
		}
	}
	return counts, nil
}

// ExportRedacted writes a PII-free, path-free, salary-free export of one
// applicant's configuration shape and redacted funnel counts.
func ExportRedacted(dataRoot, applicantID, outPath string) error {
	paths, err := PathsFor(dataRoot, applicantID)
	if err != nil {
		return err
	}
	cfg, err := LoadConfig(paths.ConfigPath)
	if err != nil {
		return err
	}
	counts := map[string]int{}
	if _, err := os.Stat(paths.DBPath); err == nil {
		if conn, err := OpenApplicantDB(paths); err == nil {
			defer conn.Close()
			if c, qErr := QueryFunnelCounts(conn, applicantID); qErr == nil {
				counts = c
			}
		}
	}
	payload := map[string]any{
		"schema":          "career_agent.redacted_export/v1",
		"exported_at":     time.Now().UTC().Format(time.RFC3339),
		"applicant_id":    applicantID,
		"confirmed":       cfg.Applicant.Confirmed,
		"active_campaign": cfg.ActiveCampaign,
		"campaign_count":  len(cfg.Campaigns),
		"resume_count":    len(cfg.Applicant.Resumes),
		"evidence_count":  len(cfg.EvidenceSources),
		"funnel_counts":   counts,
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	return writePrivateAtomic(outPath, append(raw, '\n'))
}

// DeleteApplicant permanently deletes one applicant's isolated directory only
// when explicitly confirmed.
func DeleteApplicant(dataRoot, applicantID string, confirm bool) error {
	if !confirm {
		return errors.New("deleting applicant data requires explicit --confirm")
	}
	paths, err := PathsFor(dataRoot, applicantID)
	if err != nil {
		return err
	}
	info, err := os.Lstat(paths.Root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to delete symbolic link %q", paths.Root)
	}
	return os.RemoveAll(paths.Root)
}
