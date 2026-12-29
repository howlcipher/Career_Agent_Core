package evidence

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/howlcipher/Career_Agent_Core/pkg/security"
	"github.com/howlcipher/Career_Agent_Core/pkg/workspace"
)

// CanonicalItem is one evidence-backed item with explicit provenance so drafts
// never upgrade independent/academic/provisional work into verified paid claims.
type CanonicalItem struct {
	ID          string   `json:"id"`
	Kind        string   `json:"kind"` // experience, achievement, skill, highlight, project, education, positioning
	Title       string   `json:"title,omitempty"`
	Company     string   `json:"company,omitempty"`
	DateRange   string   `json:"date_range,omitempty"`
	Text        string   `json:"text"`
	Provenance  string   `json:"provenance"` // paid, independent_ai_assisted, academic, provisional
	Provisional bool     `json:"provisional,omitempty"`
	Keywords    []string `json:"keywords,omitempty"`
}

type VariantSpec struct {
	ID         string   `json:"id"`
	Label      string   `json:"label"`
	Audience   string   `json:"audience"`
	Title      string   `json:"title"`
	File       string   `json:"file"`
	FullPath   string   `json:"full_path"`
	SHA256     string   `json:"sha256"`
	Primary    bool     `json:"primary"`
	SkillIDs   []string `json:"skill_ids,omitempty"`
	ProjectIDs []string `json:"project_ids,omitempty"`
	Keywords   []string `json:"keywords,omitempty"`
}

type AliasCheck struct {
	File        string `json:"file"`
	TargetKey   string `json:"target_variant"`
	TargetFile  string `json:"target_file"`
	Matches     bool   `json:"matches"`
	AliasSHA256 string `json:"alias_sha256,omitempty"`
}

type SourceSnapshot struct {
	SourceID      string                   `json:"source_id"`
	Kind          string                   `json:"kind"`
	Path          string                   `json:"path"`
	Revision      string                   `json:"revision"`
	LoadedAt      string                   `json:"loaded_at"`
	Items         map[string]CanonicalItem `json:"items"`
	Variants      []VariantSpec            `json:"variants,omitempty"`
	Aliases       []AliasCheck             `json:"aliases,omitempty"`
	BannedPhrases []string                 `json:"banned_phrases,omitempty"`
	DriftIssues   []string                 `json:"drift_issues,omitempty"`
	RawPersonal   map[string]any           `json:"-"`
}

type TailorResult struct {
	VariantID  string `json:"variant_id"`
	Path       string `json:"path"`
	SHA256     string `json:"sha256"`
	Tailored   bool   `json:"tailored"`
	Disclosure string `json:"disclosure"`
	PageCount  int    `json:"page_count,omitempty"`
}

type ReconciliationEntry struct {
	Field  string `json:"field"`
	Status string `json:"status"` // aligned, stale, missing_in_private, human_only_preserved
	Source string `json:"source"`
	Note   string `json:"note"`
}

type ReconciliationDiff struct {
	SourceID       string                `json:"source_id"`
	SourceRevision string                `json:"source_revision"`
	Entries        []ReconciliationEntry `json:"entries"`
	HasConflicts   bool                  `json:"has_conflicts"`
}

var digitRe = regexp.MustCompile(`\d`)

func FileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func readGitRevision(dir string) string {
	cmd := exec.Command("git", "-C", dir, "rev-parse", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// LoadSnapshot reads a configured evidence source strictly read-only.
func LoadSnapshot(src workspace.EvidenceSource) (*SourceSnapshot, error) {
	snap := &SourceSnapshot{
		SourceID: src.ID,
		Kind:     src.Kind,
		Path:     src.Path,
		LoadedAt: time.Now().UTC().Format(time.RFC3339),
		Items:    map[string]CanonicalItem{},
	}
	info, err := os.Stat(src.Path)
	if err != nil {
		return nil, fmt.Errorf("evidence source %q unavailable: %w", src.ID, err)
	}
	if info.IsDir() {
		snap.Revision = readGitRevision(src.Path)
	} else {
		if h, err := FileSHA256(src.Path); err == nil {
			snap.Revision = h[:16]
		}
	}

	switch src.Kind {
	case "pdf", "text":
		text, err := workspace.ExtractResumeText(src.Path)
		if err != nil {
			return nil, err
		}
		snap.Items["doc-"+src.ID] = CanonicalItem{
			ID:         "doc-" + src.ID,
			Kind:       "document",
			Text:       text,
			Provenance: "applicant_supplied",
		}
		return snap, nil
	case "mapped_json":
		return loadMappedJSON(src, snap)
	case "portfolio_variants":
		return loadPortfolioVariants(src, snap)
	default:
		return nil, fmt.Errorf("unsupported evidence source kind %q", src.Kind)
	}
}

func loadMappedJSON(src workspace.EvidenceSource, snap *SourceSnapshot) (*SourceSnapshot, error) {
	raw, err := os.ReadFile(src.Path)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse mapped_json %q: %w", src.Path, err)
	}
	setRevisionFromBytes(snap, raw)
	for logical, key := range src.FieldMap {
		if val, ok := doc[key]; ok {
			b, _ := json.Marshal(val)
			snap.Items["mapped-"+logical] = CanonicalItem{
				ID:         "mapped-" + logical,
				Kind:       logical,
				Text:       string(b),
				Provenance: "mapped_json",
			}
		} else {
			snap.DriftIssues = append(snap.DriftIssues, fmt.Sprintf("mapped key %q missing for %q", key, logical))
		}
	}
	return snap, nil
}

func loadPortfolioVariants(src workspace.EvidenceSource, snap *SourceSnapshot) (*SourceSnapshot, error) {
	baseDir := src.Path
	resumePath := filepath.Join(baseDir, "resume.json")
	if info, err := os.Stat(src.Path); err == nil && !info.IsDir() {
		resumePath = src.Path
		baseDir = filepath.Dir(src.Path)
	}
	if snap.Revision == "" {
		snap.Revision = readGitRevision(baseDir)
	}
	raw, err := os.ReadFile(resumePath)
	if err != nil {
		return nil, fmt.Errorf("read canonical resume json: %w", err)
	}
	setRevisionFromBytes(snap, raw)
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse canonical resume json: %w", err)
	}
	if p, ok := doc["personal"].(map[string]any); ok {
		snap.RawPersonal = p
	}
	indexPortfolioItems(doc, snap)

	variantsPath := src.VariantsPath
	if variantsPath == "" {
		variantsPath = filepath.Join(baseDir, "resume_variants.json")
	}
	if vRaw, err := os.ReadFile(variantsPath); err == nil {
		parsePortfolioVariants(baseDir, vRaw, snap)
	} else {
		snap.DriftIssues = append(snap.DriftIssues, fmt.Sprintf("variants file unavailable: %v", err))
	}

	recPath := src.ReconciliationPath
	if recPath == "" {
		candidate := filepath.Join(baseDir, "documentation", "career_evidence_reconciliation.md")
		if _, err := os.Stat(candidate); err == nil {
			recPath = candidate
		}
	}
	if recPath != "" {
		if recBytes, err := os.ReadFile(recPath); err == nil {
			snap.BannedPhrases = extractReviewRestrictions(string(recBytes))
		}
	}
	return snap, nil
}

func setRevisionFromBytes(snap *SourceSnapshot, raw []byte) {
	if snap.Revision == "" {
		sum := sha256.Sum256(raw)
		snap.Revision = hex.EncodeToString(sum[:8])
	}
}

func mapEntryWithID(entry any) (map[string]any, string, bool) {
	m, ok := entry.(map[string]any)
	if !ok {
		return nil, "", false
	}
	id, _ := m["id"].(string)
	return m, id, id != ""
}

func indexPortfolioItems(doc map[string]any, snap *SourceSnapshot) {
	str := func(m map[string]any, k string) string {
		if v, ok := m[k].(string); ok {
			return v
		}
		return ""
	}
	strSlice := func(m map[string]any, k string) []string {
		arr, _ := m[k].([]any)
		out := make([]string, 0, len(arr))
		for _, v := range arr {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}

	for _, key := range []string{"positioningStatements", "skills", "pdfEngineeringHighlights", "education"} {
		arr, ok := doc[key].([]any)
		if !ok {
			continue
		}
		for _, entry := range arr {
			m, id, ok := mapEntryWithID(entry)
			if !ok {
				continue
			}
			textParts := []string{str(m, "text"), str(m, "category"), str(m, "name"), str(m, "degree"), str(m, "school")}
			kws := strSlice(m, "tags")
			prov := "canonical"
			if key == "education" {
				prov = "academic"
			}
			snap.Items[id] = CanonicalItem{
				ID:         id,
				Kind:       key,
				Title:      str(m, "category") + str(m, "name") + str(m, "degree"),
				DateRange:  str(m, "date"),
				Text:       strings.TrimSpace(strings.Join(textParts, " ")),
				Provenance: prov,
				Keywords:   kws,
			}
		}
	}
	if exps, ok := doc["experience"].([]any); ok {
		for _, entry := range exps {
			m, id, hasID := mapEntryWithID(entry)
			if m == nil {
				continue
			}
			title := str(m, "officialTitle")
			if title == "" {
				title = str(m, "title")
			}
			company := str(m, "company")
			date := str(m, "date")
			if hasID {
				snap.Items[id] = CanonicalItem{
					ID:         id,
					Kind:       "experience",
					Title:      title,
					Company:    company,
					DateRange:  date,
					Text:       title + " at " + company + " (" + date + ")",
					Provenance: "paid",
				}
			}
			if achs, ok := m["achievements"].([]any); ok {
				for _, a := range achs {
					am, ok := a.(map[string]any)
					if !ok {
						continue
					}
					aid := str(am, "id")
					if aid == "" {
						continue
					}
					snap.Items[aid] = CanonicalItem{
						ID:          aid,
						Kind:        "achievement",
						Company:     company,
						DateRange:   date,
						Text:        str(am, "text"),
						Provenance:  "paid",
						Provisional: strings.Contains(strings.ToLower(str(am, "evidenceStatus")), "provisional"),
					}
				}
			}
		}
	}
	if projs, ok := doc["projects"].([]any); ok {
		for _, entry := range projs {
			m, id, ok := mapEntryWithID(entry)
			if !ok {
				continue
			}
			snap.Items[id] = CanonicalItem{
				ID:         id,
				Kind:       "project",
				Title:      str(m, "name"),
				Text:       strings.TrimSpace(str(m, "name") + " - " + str(m, "subtitle") + " " + strings.Join(strSlice(m, "highlights"), "; ")),
				Provenance: "independent_ai_assisted",
			}
		}
	}
}

func parsePortfolioVariants(baseDir string, raw []byte, snap *SourceSnapshot) {
	if digitRe.Match(raw) {
		snap.DriftIssues = append(snap.DriftIssues, "resume_variants.json contains digits (expected digit-free IDs/presentation text)")
	}
	var vf struct {
		Compatibility struct {
			File    string `json:"file"`
			Variant string `json:"variant"`
		} `json:"compatibility"`
		Variants map[string]struct {
			Label      string   `json:"label"`
			Audience   string   `json:"audience"`
			File       string   `json:"file"`
			Title      string   `json:"title"`
			Listing    string   `json:"listing"`
			SkillIDs   []string `json:"skillIds"`
			ProjectIDs []string `json:"projectIds"`
		} `json:"variants"`
	}
	if err := json.Unmarshal(raw, &vf); err != nil {
		snap.DriftIssues = append(snap.DriftIssues, fmt.Sprintf("invalid resume_variants.json: %v", err))
		return
	}
	keys := make([]string, 0, len(vf.Variants))
	for k := range vf.Variants {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	byKey := map[string]VariantSpec{}
	for _, k := range keys {
		v := vf.Variants[k]
		full := filepath.Join(baseDir, v.File)
		hash, err := FileSHA256(full)
		if err != nil {
			snap.DriftIssues = append(snap.DriftIssues, fmt.Sprintf("variant %q PDF unreadable (%s): %v", k, v.File, err))
		}
		var kws []string
		for _, sid := range v.SkillIDs {
			if it, ok := snap.Items[sid]; ok {
				kws = append(kws, it.Keywords...)
			} else {
				snap.DriftIssues = append(snap.DriftIssues, fmt.Sprintf("variant %q references unknown skillId %q", k, sid))
			}
		}
		spec := VariantSpec{
			ID:         k,
			Label:      v.Label,
			Audience:   v.Audience,
			Title:      v.Title,
			File:       v.File,
			FullPath:   full,
			SHA256:     hash,
			Primary:    v.Listing == "primary" || v.Listing == "",
			SkillIDs:   v.SkillIDs,
			ProjectIDs: v.ProjectIDs,
			Keywords:   kws,
		}
		byKey[k] = spec
		snap.Variants = append(snap.Variants, spec)
	}
	if vf.Compatibility.File != "" && vf.Compatibility.Variant != "" {
		aliasPath := filepath.Join(baseDir, vf.Compatibility.File)
		target, ok := byKey[vf.Compatibility.Variant]
		aliasHash, aErr := FileSHA256(aliasPath)
		check := AliasCheck{
			File:        vf.Compatibility.File,
			TargetKey:   vf.Compatibility.Variant,
			TargetFile:  target.File,
			AliasSHA256: aliasHash,
			Matches:     ok && aErr == nil && aliasHash != "" && aliasHash == target.SHA256,
		}
		if !check.Matches {
			snap.DriftIssues = append(snap.DriftIssues, fmt.Sprintf("compatibility alias %q does not match variant %q byte-for-byte", check.File, check.TargetKey))
		}
		snap.Aliases = append(snap.Aliases, check)
	}
}

func extractReviewRestrictions(markdown string) []string {
	defaults := []string{
		"zero-downtime", "zero outage", "zero-outage", "secret rotation",
		"automated rollback", "autonomous multi-agent", "zero production regression",
	}
	low := strings.ToLower(markdown)
	out := make([]string, 0, len(defaults))
	for _, phrase := range defaults {
		if strings.Contains(low, phrase) {
			out = append(out, phrase)
		}
	}
	if len(out) == 0 {
		return defaults
	}
	return out
}

// SelectVariant picks the strongest configured variant strictly from actual
// posting duties/description overlap with each variant's audience and keywords.
// Compatibility aliases are never returned as variants.
func SelectVariant(snap *SourceSnapshot, title, description string) (*VariantSpec, string, error) {
	if snap == nil || len(snap.Variants) == 0 {
		return nil, "", errors.New("no variants configured in evidence snapshot")
	}
	corpus := strings.ToLower(title + " " + description)
	bestIdx := 0
	bestScore := -1
	bestReason := ""
	for i := range snap.Variants {
		v := snap.Variants[i]
		score := 0
		var hits []string
		// Domain-neutral scoring: audience words + skill keywords + variant id tokens
		tokens := tokenizeTerms(v.ID + " " + v.Audience + " " + v.Label)
		for _, kw := range v.Keywords {
			lk := strings.ToLower(kw)
			if len(lk) >= 3 && strings.Contains(corpus, lk) {
				score += 2
				hits = append(hits, kw)
			}
		}
		for _, tok := range tokens {
			if len(tok) >= 4 && strings.Contains(corpus, tok) {
				score += 3
				hits = append(hits, tok)
			}
		}
		// Favor primary variant on ties so software/internal-tools roles pick primary cleanly.
		if v.Primary {
			score += 1
		}
		if score > bestScore {
			bestScore = score
			bestIdx = i
			if len(hits) > 5 {
				hits = hits[:5]
			}
			bestReason = fmt.Sprintf("matched variant %q on terms: %s", v.ID, strings.Join(dedupeStrings(hits), ", "))
		}
	}
	selected := snap.Variants[bestIdx]
	return &selected, bestReason, nil
}

func tokenizeTerms(s string) []string {
	cleaned := strings.NewReplacer("_", " ", "-", " ", ",", " ", "/", " ", "&", " ").Replace(strings.ToLower(s))
	stop := map[string]bool{"roles": true, "resume": true, "with": true, "from": true, "that": true, "this": true, "engineering": true, "engineer": true}
	var out []string
	for _, tok := range strings.Fields(cleaned) {
		if len(tok) >= 4 && !stop[tok] {
			out = append(out, tok)
		}
	}
	return dedupeStrings(out)
}

func dedupeStrings(in []string) []string {
	var out []string
	for _, s := range in {
		if s == "" {
			continue
		}
		dup := false
		for _, existing := range out {
			if existing == s {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, s)
		}
	}
	return out
}

// StageTailoredPDF attempts optional isolated per-job PDF generation inside
// stagingDir (never touching the source checkout). If disabled or generation
// fails, it falls back to the verified original PDF with an explicit disclosure.
func StageTailoredPDF(snap *SourceSnapshot, variant *VariantSpec, stagingDir, artifactDir, jobID string, allowTailor bool, tailorScript string) (TailorResult, error) {
	if variant == nil || variant.FullPath == "" {
		return TailorResult{}, errors.New("missing variant PDF")
	}
	if err := os.MkdirAll(artifactDir, security.PrivateDirMode); err != nil {
		return TailorResult{}, err
	}
	fallback := func(reason string) (TailorResult, error) {
		hash, err := FileSHA256(variant.FullPath)
		if err != nil {
			return TailorResult{}, err
		}
		return TailorResult{
			VariantID:  variant.ID,
			Path:       variant.FullPath,
			SHA256:     hash,
			Tailored:   false,
			Disclosure: reason,
		}, nil
	}
	if !allowTailor || strings.TrimSpace(tailorScript) == "" {
		return fallback("Using verified original PDF; no tailoring was performed.")
	}
	baseDir := snap.Path
	if info, err := os.Stat(snap.Path); err == nil && !info.IsDir() {
		baseDir = filepath.Dir(snap.Path)
	}
	workDir, err := os.MkdirTemp(stagingDir, "tailor-"+jobID+"-")
	if err != nil {
		return fallback(fmt.Sprintf("Tailoring skipped (staging dir error: %v); using verified original PDF.", err))
	}
	defer os.RemoveAll(workDir)
	for _, name := range []string{"resume.json", "resume_variants.json"} {
		if data, err := os.ReadFile(filepath.Join(baseDir, name)); err == nil {
			_ = os.WriteFile(filepath.Join(workDir, name), data, security.PrivateFileMode)
		}
	}
	scriptCopy := filepath.Join(workDir, "scripts", filepath.Base(tailorScript))
	if err := os.MkdirAll(filepath.Dir(scriptCopy), security.PrivateDirMode); err != nil {
		return fallback("Tailoring skipped (script staging error); using verified original PDF.")
	}
	scriptBytes, err := os.ReadFile(tailorScript)
	if err != nil {
		return fallback("Tailoring skipped (script unreadable); using verified original PDF.")
	}
	if err := os.WriteFile(scriptCopy, scriptBytes, security.PrivateFileMode); err != nil {
		return fallback("Tailoring skipped (script copy failed); using verified original PDF.")
	}
	cmd := exec.Command("python3", scriptCopy)
	cmd.Dir = workDir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fallback(fmt.Sprintf("Isolated tailoring failed (%v); fell back to verified original PDF with no tailoring.", err))
	}
	genPath := filepath.Join(workDir, variant.File)
	txt, err := workspace.ExtractResumeText(genPath)
	if err != nil || len(strings.TrimSpace(txt)) < 100 {
		return fallback("Generated PDF failed text verification; fell back to verified original PDF with no tailoring.")
	}
	dest := filepath.Join(artifactDir, jobID+"-"+variant.File)
	data, err := os.ReadFile(genPath)
	if err != nil {
		return fallback("Generated PDF unreadable; fell back to verified original PDF with no tailoring.")
	}
	if err := os.WriteFile(dest, data, security.PrivateFileMode); err != nil {
		return fallback("Could not store tailored copy; fell back to verified original PDF with no tailoring.")
	}
	hash, _ := FileSHA256(dest)
	return TailorResult{
		VariantID:  variant.ID,
		Path:       dest,
		SHA256:     hash,
		Tailored:   true,
		Disclosure: fmt.Sprintf("Generated isolated per-job copy of variant %q from revision %s.", variant.ID, snap.Revision),
	}, nil
}

// ReconcilePrivateFacts produces one compact non-PII diff comparing private
// applicant configuration against the canonical evidence snapshot while
// preserving human-only decisions.
func ReconcilePrivateFacts(cfg *workspace.Config, snap *SourceSnapshot) ReconciliationDiff {
	diff := ReconciliationDiff{
		SourceID:       snap.SourceID,
		SourceRevision: snap.Revision,
	}
	add := func(field, status, note string) {
		if status == "stale" || status == "missing_in_private" {
			diff.HasConflicts = true
		}
		diff.Entries = append(diff.Entries, ReconciliationEntry{
			Field:  field,
			Status: status,
			Source: snap.SourceID,
			Note:   note,
		})
	}
	if snap.RawPersonal != nil {
		if name, ok := snap.RawPersonal["name"].(string); ok && name != "" {
			if cfg.Applicant.Identity.FullName == name {
				add("identity.full_name", "aligned", "matches canonical source")
			} else {
				add("identity.full_name", "stale", "private full_name differs from canonical source")
			}
		}
		for _, linkKey := range []string{"linkedin", "github"} {
			if srcURL, ok := snap.RawPersonal[linkKey].(string); ok && srcURL != "" {
				if cfg.Applicant.Links[linkKey] == srcURL {
					add("links."+linkKey, "aligned", "matches canonical source")
				} else if cfg.Applicant.Links[linkKey] == "" {
					add("links."+linkKey, "missing_in_private", "present in canonical source, empty in private config")
				} else {
					add("links."+linkKey, "stale", "differs from canonical source")
				}
			}
		}
	}
	// Record variant alignment without touching human-only answers.
	if len(snap.Variants) > 0 {
		primaryCount := 0
		for _, r := range cfg.Applicant.Resumes {
			if r.AliasOf == "" {
				primaryCount++
			}
		}
		if primaryCount == len(snap.Variants) {
			add("applicant.resumes", "aligned", fmt.Sprintf("%d approved variants registered", len(snap.Variants)))
		} else {
			add("applicant.resumes", "stale", fmt.Sprintf("private config has %d non-alias resumes; source defines %d variants", primaryCount, len(snap.Variants)))
		}
	}
	for _, issue := range snap.DriftIssues {
		add("schema_drift", "stale", issue)
	}
	add("human_only_fields", "human_only_preserved", "work authorization, compensation floor, disclosures, and EEO remain owner-controlled")
	return diff
}

// ValidateDraftClaims verifies that every cited evidence ID exists in the
// applicant snapshot and no prohibited/unverified phrase appears in draft text.
func ValidateDraftClaims(text string, citedIDs []string, snap *SourceSnapshot) []string {
	var errs []string
	low := strings.ToLower(text)
	if snap != nil {
		for _, id := range citedIDs {
			if _, ok := snap.Items[id]; !ok {
				errs = append(errs, fmt.Sprintf("unknown evidence_id %q", id))
			}
		}
		for _, banned := range snap.BannedPhrases {
			if strings.Contains(low, strings.ToLower(banned)) {
				errs = append(errs, fmt.Sprintf("prohibited unverified phrase detected: %q", banned))
			}
		}
	}
	for _, placeholder := range []string{"[company]", "[role]", "{{", "}}", "todo:", "tbd"} {
		if strings.Contains(low, placeholder) {
			errs = append(errs, fmt.Sprintf("stale placeholder detected: %q", placeholder))
		}
	}
	return errs
}
