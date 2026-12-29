package workspace

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/howlcipher/Career_Agent_Core/pkg/security"
	"gopkg.in/yaml.v3"
)

var (
	validWorkArrangements = map[string]bool{
		"remote_only": true, "hybrid_ok": true, "onsite_ok": true, "no_preference": true,
	}
	validTravelPolicies = map[string]bool{
		"none": true, "limited": true, "any": true, "no_preference": true,
	}
	validBrowserModes = map[string]bool{
		"visible": true, "disabled": true,
	}
	validEvidenceKinds = map[string]bool{
		"pdf": true, "text": true, "mapped_json": true, "portfolio_variants": true,
	}
	validUnknownPayPolicies = map[string]bool{
		"needs_verification": true, "allow": true, "reject": true,
	}
)

func LoadConfig(path string) (*Config, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("refusing symbolic link config %q", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var cfg Config
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("invalid config YAML in %q: %w", path, err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("config %q contains unexpected trailing YAML document", path)
	}
	return &cfg, nil
}

func SaveConfig(path string, cfg *Config) error {
	security.SetPrivateUmask()
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	return writePrivateAtomic(path, data)
}

func writePrivateAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), security.PrivateDirMode); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, security.PrivateFileMode)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, security.PrivateFileMode); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	committed = true
	return nil
}

// ValidateConfig checks structural validity, explicit unset-vs-unrestricted
// invariants, applicant ID binding, and non-submission enforcement.
func ValidateConfig(cfg *Config, expectedApplicantID string, requireConfirmed bool) []ValidationIssue {
	var issues []ValidationIssue
	add := func(field, issue, remedy string) {
		issues = append(issues, ValidationIssue{Field: field, Issue: issue, Remedy: remedy})
	}
	if cfg == nil {
		add("config", "configuration is missing", "run career-agent init or copy config.example.yaml")
		return issues
	}
	if cfg.SchemaVersion != SchemaVersion {
		add("schema_version", fmt.Sprintf("unsupported schema_version %d (expected %d)", cfg.SchemaVersion, SchemaVersion), "set schema_version: 1")
	}
	if err := ValidateApplicantID(cfg.Applicant.ID); err != nil {
		add("applicant.id", err.Error(), "set a lowercase alphanumeric applicant id")
	}
	if expectedApplicantID != "" && cfg.Applicant.ID != expectedApplicantID {
		add("applicant.id", fmt.Sprintf("config applicant.id %q does not match requested %q", cfg.Applicant.ID, expectedApplicantID), "pass the matching --applicant id or use the right data root")
	}
	if requireConfirmed && !cfg.Applicant.Confirmed {
		add("applicant.confirmed", "applicant profile facts are not confirmed yet", "review extracted facts and set applicant.confirmed: true (or run init --confirm)")
	}
	if strings.TrimSpace(cfg.Applicant.Identity.FullName) == "" {
		add("applicant.identity.full_name", "missing applicant full name", "populate applicant.identity.full_name")
	}
	if strings.TrimSpace(cfg.Applicant.Identity.Email) == "" {
		add("applicant.identity.email", "missing applicant email", "populate applicant.identity.email")
	}
	if strings.TrimSpace(cfg.Applicant.Identity.Country) == "" {
		add("applicant.identity.country", "missing applicant country", "set applicant.identity.country (e.g. US)")
	}
	if len(cfg.Applicant.Resumes) == 0 {
		add("applicant.resumes", "no approved resume files configured", "add at least one resume entry pointing to an approved PDF or text file")
	}
	seenResumes := map[string]bool{}
	for i, r := range cfg.Applicant.Resumes {
		if strings.TrimSpace(r.ID) == "" || strings.TrimSpace(r.Path) == "" {
			add(fmt.Sprintf("applicant.resumes[%d]", i), "resume entry requires id and path", "set both id and path")
			continue
		}
		if seenResumes[r.ID] {
			add(fmt.Sprintf("applicant.resumes[%d].id", i), fmt.Sprintf("duplicate resume id %q", r.ID), "use unique resume IDs")
		}
		seenResumes[r.ID] = true
	}

	if cfg.Execution.LegacyAutoSubmit {
		add("execution.auto_submit", "legacy auto_submit is forbidden in the interactive-agent workflow", "remove auto_submit and keep manual_submission_only: true")
	}
	if !cfg.Execution.ManualSubmissionOnly {
		add("execution.manual_submission_only", "manual_submission_only must be true", "set execution.manual_submission_only: true")
	}
	if !validBrowserModes[cfg.Execution.BrowserMode] {
		add("execution.browser_mode", fmt.Sprintf("invalid browser_mode %q", cfg.Execution.BrowserMode), "set browser_mode to visible or disabled")
	}

	if strings.TrimSpace(cfg.ActiveCampaign) == "" {
		add("active_campaign", "no active campaign selected", "set active_campaign to a key under campaigns")
	} else if camp, ok := cfg.Campaigns[cfg.ActiveCampaign]; !ok {
		add("active_campaign", fmt.Sprintf("active_campaign %q does not exist in campaigns", cfg.ActiveCampaign), "define the campaign under campaigns or fix active_campaign")
	} else {
		validateCampaign(cfg.ActiveCampaign, camp, add)
	}

	for i, src := range cfg.EvidenceSources {
		if !validEvidenceKinds[src.Kind] {
			add(fmt.Sprintf("evidence_sources[%d].kind", i), fmt.Sprintf("unsupported evidence source kind %q", src.Kind), "use pdf, text, mapped_json, or portfolio_variants")
		}
		if strings.TrimSpace(src.ID) == "" || strings.TrimSpace(src.Path) == "" {
			add(fmt.Sprintf("evidence_sources[%d]", i), "evidence source requires id and path", "set both id and path")
		}
		if !src.ReadOnly {
			add(fmt.Sprintf("evidence_sources[%d].read_only", i), "connected evidence sources must be read_only: true", "set read_only: true so source checkouts are never mutated")
		}
	}
	return issues
}

func validateCampaign(name string, c CampaignConfig, add func(string, string, string)) {
	prefix := "campaigns." + name
	if len(c.RoleFamilies) == 0 && len(c.Keywords) == 0 {
		add(prefix+".role_families", "neither role_families nor keywords configured", "specify target role families or search keywords")
	}
	if strings.TrimSpace(c.Country) == "" {
		add(prefix+".country", "campaign country is unset", "set country (e.g. US)")
	}
	if !c.RegionsNoPreference && len(c.EligibleRegions) == 0 {
		add(prefix+".eligible_regions", "eligible_regions is unset", "list eligible regions/states or set regions_no_preference: true")
	}
	if !validWorkArrangements[c.WorkArrangement] {
		add(prefix+".work_arrangement", fmt.Sprintf("invalid or unset work_arrangement %q", c.WorkArrangement), "set remote_only, hybrid_ok, onsite_ok, or no_preference")
	}
	if !validTravelPolicies[c.TravelPolicy] {
		add(prefix+".travel_policy", fmt.Sprintf("invalid or unset travel_policy %q", c.TravelPolicy), "set none, limited, any, or no_preference")
	}
	if !c.Employment.NoPreference && len(c.Employment.AllowedRelationships) == 0 {
		add(prefix+".employment", "employment policy is unset", "set allowed_relationships (e.g. [direct_w2]) or no_preference: true")
	}
	if !c.Compensation.NoMinimum {
		if c.Compensation.BasePayFloor == nil || *c.Compensation.BasePayFloor <= 0 {
			add(prefix+".compensation.base_pay_floor", "base_pay_floor is unset", "set a positive base_pay_floor or set no_minimum: true")
		}
		if strings.TrimSpace(c.Compensation.Currency) == "" || strings.TrimSpace(c.Compensation.PayPeriod) == "" {
			add(prefix+".compensation", "currency and pay_period are required when base_pay_floor is set", "set currency (e.g. USD) and pay_period (annual or hourly)")
		}
	}
	if c.Compensation.UnknownPayPolicy != "" && !validUnknownPayPolicies[c.Compensation.UnknownPayPolicy] {
		add(prefix+".compensation.unknown_pay_policy", fmt.Sprintf("invalid unknown_pay_policy %q", c.Compensation.UnknownPayPolicy), "set needs_verification, allow, or reject")
	}
	if c.BatchSize <= 0 {
		add(prefix+".batch_size", "batch_size must be positive", "set batch_size (e.g. 10)")
	}
}

func maskValue(v string) string {
	if strings.TrimSpace(v) == "" {
		return ""
	}
	return "[MASKED]"
}

// ResolveConfigView returns resolved settings and their provenance, masking
// sensitive contact info and private compensation floors when maskSensitive is true.
func ResolveConfigView(cfg *Config, dataRoot string, maskSensitive bool) ResolvedView {
	camp := cfg.Campaigns[cfg.ActiveCampaign]
	email := cfg.Applicant.Identity.Email
	phone := cfg.Applicant.Identity.Phone
	var floor any = camp.Compensation.BasePayFloor
	var preferred any = camp.Compensation.PreferredPay
	if maskSensitive {
		email = maskValue(email)
		phone = maskValue(phone)
		if camp.Compensation.BasePayFloor != nil {
			floor = "[MASKED]"
		}
		if camp.Compensation.PreferredPay != nil {
			preferred = "[MASKED]"
		}
	}
	sources := map[string]any{
		"data_root":      "resolved_flag_or_env_or_xdg",
		"config_file":    "config.yaml",
		"manual_submit":  "enforced_invariant",
		"evidence_count": len(cfg.EvidenceSources),
	}
	if strings.TrimSpace(os.Getenv(DataRootEnv)) != "" {
		sources["data_root"] = "env:" + DataRootEnv
	}
	settings := map[string]any{
		"identity": map[string]any{
			"full_name": cfg.Applicant.Identity.FullName,
			"email":     email,
			"phone":     phone,
			"country":   cfg.Applicant.Identity.Country,
			"region":    cfg.Applicant.Identity.Region,
		},
		"campaign": map[string]any{
			"name":                  cfg.ActiveCampaign,
			"role_families":         camp.RoleFamilies,
			"country":               camp.Country,
			"eligible_regions":      camp.EligibleRegions,
			"regions_no_preference": camp.RegionsNoPreference,
			"work_arrangement":      camp.WorkArrangement,
			"travel_policy":         camp.TravelPolicy,
			"employment":            camp.Employment,
			"compensation": map[string]any{
				"currency":           camp.Compensation.Currency,
				"pay_period":         camp.Compensation.PayPeriod,
				"base_pay_floor":     floor,
				"preferred_pay":      preferred,
				"no_minimum":         camp.Compensation.NoMinimum,
				"unknown_pay_policy": camp.Compensation.UnknownPayPolicy,
				"ignore_non_base":    camp.Compensation.IgnoreNonBase,
			},
			"batch_size": camp.BatchSize,
		},
		"execution": map[string]any{
			"browser_mode":           cfg.Execution.BrowserMode,
			"manual_submission_only": cfg.Execution.ManualSubmissionOnly,
			"optional_integrations":  cfg.Execution.OptionalIntegrations,
		},
		"resumes": cfg.Applicant.Resumes,
	}
	return ResolvedView{
		SchemaVersion:  cfg.SchemaVersion,
		DataRoot:       dataRoot,
		ApplicantID:    cfg.Applicant.ID,
		Confirmed:      cfg.Applicant.Confirmed,
		ActiveCampaign: cfg.ActiveCampaign,
		Masked:         maskSensitive,
		Sources:        sources,
		Settings:       settings,
	}
}

// BlankTemplate returns a clean, fictional starter configuration with explicit
// unrestricted examples and zero owner-specific defaults.
func BlankTemplate() Config {
	return Config{
		SchemaVersion: SchemaVersion,
		Applicant: ApplicantConfig{
			ID:        "example-applicant",
			Confirmed: false,
			Identity: Identity{
				FullName: "YOUR FULL NAME",
				Email:    "you@example.com",
				Phone:    "",
				Location: "City, Region",
				Country:  "US",
				Region:   "",
			},
			Links: map[string]string{
				"linkedin": "",
				"website":  "",
			},
			Resumes: []ResumeAsset{
				{
					ID:       "primary",
					Path:     "/path/to/your/resume.pdf",
					Label:    "Primary Resume",
					Audience: "Target roles",
					Primary:  true,
				},
			},
			ReusableAnswers: map[string]string{},
			DisclosureRules: []string{},
		},
		ActiveCampaign: "default",
		Campaigns: map[string]CampaignConfig{
			"default": {
				Name:                "Default Job Search",
				RoleFamilies:        []string{"Example Role Title"},
				Keywords:            []string{"keyword-one"},
				Country:             "US",
				RegionsNoPreference: true,
				WorkArrangement:     "no_preference",
				TravelPolicy:        "no_preference",
				Employment: EmploymentPolicy{
					NoPreference: true,
				},
				Compensation: CompensationPolicy{
					Currency:         "USD",
					PayPeriod:        "annual",
					NoMinimum:        true,
					UnknownPayPolicy: "needs_verification",
					IgnoreNonBase:    true,
				},
				MaxAgeDays: 30,
				Sources:    []string{"manual", "greenhouse", "lever", "ashby"},
				BatchSize:  10,
			},
		},
		Execution: ExecutionConfig{
			InteractiveAgent: "auto",
			BrowserMode:      "visible",
			DocumentHandling: DocumentHandling{
				PreferVerifiedPDF:      true,
				AllowIsolatedTailoring: false,
			},
			ReviewPreferences: ReviewPreferences{
				GroupEquivalentQuestions: true,
				KeepBrowserOpen:          true,
			},
			BatchBudget:          10,
			DiscoveryCap:         100,
			RetentionDays:        90,
			ManualSubmissionOnly: true,
		},
		EvidenceSources: []EvidenceSource{},
	}
}
