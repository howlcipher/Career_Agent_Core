package workspace

// SchemaVersion is the current versioned configuration format for isolated
// single-applicant installations.
const SchemaVersion = 1

// Config strictly separates applicant identity/facts, campaign rules,
// execution policy, and optional evidence sources.
type Config struct {
	SchemaVersion   int                       `yaml:"schema_version" json:"schema_version"`
	Applicant       ApplicantConfig           `yaml:"applicant" json:"applicant"`
	ActiveCampaign  string                    `yaml:"active_campaign" json:"active_campaign"`
	Campaigns       map[string]CampaignConfig `yaml:"campaigns" json:"campaigns"`
	Execution       ExecutionConfig           `yaml:"execution" json:"execution"`
	EvidenceSources []EvidenceSource          `yaml:"evidence_sources,omitempty" json:"evidence_sources,omitempty"`
}

// ApplicantConfig holds one applicant's private profile, documents, and
// reusable approved answers.
type ApplicantConfig struct {
	ID              string            `yaml:"id" json:"id"`
	Confirmed       bool              `yaml:"confirmed" json:"confirmed"`
	Identity        Identity          `yaml:"identity" json:"identity"`
	Links           map[string]string `yaml:"links,omitempty" json:"links,omitempty"`
	Experience      []ExperienceItem  `yaml:"experience,omitempty" json:"experience,omitempty"`
	Education       []EducationItem   `yaml:"education,omitempty" json:"education,omitempty"`
	Resumes         []ResumeAsset     `yaml:"resumes" json:"resumes"`
	ReusableAnswers map[string]string `yaml:"reusable_answers,omitempty" json:"reusable_answers,omitempty"`
	DisclosureRules []string          `yaml:"disclosure_rules,omitempty" json:"disclosure_rules,omitempty"`
}

type Identity struct {
	FullName       string   `yaml:"full_name" json:"full_name"`
	FirstName      string   `yaml:"first_name,omitempty" json:"first_name,omitempty"`
	LastName       string   `yaml:"last_name,omitempty" json:"last_name,omitempty"`
	Email          string   `yaml:"email" json:"email"`
	Phone          string   `yaml:"phone,omitempty" json:"phone,omitempty"`
	Location       string   `yaml:"location,omitempty" json:"location,omitempty"`
	Country        string   `yaml:"country" json:"country"`
	Region         string   `yaml:"region,omitempty" json:"region,omitempty"`
	Languages      []string `yaml:"languages,omitempty" json:"languages,omitempty"`
	WorkAuthorized *bool    `yaml:"work_authorized,omitempty" json:"work_authorized,omitempty"`
}

type ExperienceItem struct {
	ID          string `yaml:"id" json:"id"`
	Company     string `yaml:"company" json:"company"`
	Title       string `yaml:"title" json:"title"`
	StartDate   string `yaml:"start_date,omitempty" json:"start_date,omitempty"`
	EndDate     string `yaml:"end_date,omitempty" json:"end_date,omitempty"`
	Provenance  string `yaml:"provenance,omitempty" json:"provenance,omitempty"` // paid, independent, academic, prototype
	Summary     string `yaml:"summary,omitempty" json:"summary,omitempty"`
	SourceRef   string `yaml:"source_ref,omitempty" json:"source_ref,omitempty"`
	Provisional bool   `yaml:"provisional,omitempty" json:"provisional,omitempty"`
}

type EducationItem struct {
	ID        string `yaml:"id" json:"id"`
	Degree    string `yaml:"degree" json:"degree"`
	School    string `yaml:"school" json:"school"`
	Status    string `yaml:"status,omitempty" json:"status,omitempty"`
	DateRange string `yaml:"date_range,omitempty" json:"date_range,omitempty"`
	SourceRef string `yaml:"source_ref,omitempty" json:"source_ref,omitempty"`
}

type ResumeAsset struct {
	ID       string   `yaml:"id" json:"id"`
	Path     string   `yaml:"path" json:"path"`
	Label    string   `yaml:"label,omitempty" json:"label,omitempty"`
	Audience string   `yaml:"audience,omitempty" json:"audience,omitempty"`
	Keywords []string `yaml:"keywords,omitempty" json:"keywords,omitempty"`
	Primary  bool     `yaml:"primary,omitempty" json:"primary,omitempty"`
	AliasOf  string   `yaml:"alias_of,omitempty" json:"alias_of,omitempty"`
}

type CampaignConfig struct {
	Name                 string             `yaml:"name,omitempty" json:"name,omitempty"`
	RoleFamilies         []string           `yaml:"role_families" json:"role_families"`
	Industries           []string           `yaml:"industries,omitempty" json:"industries,omitempty"`
	Keywords             []string           `yaml:"keywords,omitempty" json:"keywords,omitempty"`
	RelatedTitles        []string           `yaml:"related_titles,omitempty" json:"related_titles,omitempty"`
	ResponsibilitySignal []string           `yaml:"responsibility_signals,omitempty" json:"responsibility_signals,omitempty"`
	DeprioritizeSignals  []string           `yaml:"deprioritize_signals,omitempty" json:"deprioritize_signals,omitempty"`
	Seniority            []string           `yaml:"seniority,omitempty" json:"seniority,omitempty"`
	Country              string             `yaml:"country" json:"country"`
	EligibleRegions      []string           `yaml:"eligible_regions,omitempty" json:"eligible_regions,omitempty"`
	RegionsNoPreference  bool               `yaml:"regions_no_preference,omitempty" json:"regions_no_preference,omitempty"`
	WorkArrangement      string             `yaml:"work_arrangement" json:"work_arrangement"` // remote_only, hybrid_ok, onsite_ok, no_preference
	TravelPolicy         string             `yaml:"travel_policy" json:"travel_policy"`       // none, limited, any, no_preference
	MaxTravelPercent     *int               `yaml:"max_travel_percent,omitempty" json:"max_travel_percent,omitempty"`
	Employment           EmploymentPolicy   `yaml:"employment" json:"employment"`
	Compensation         CompensationPolicy `yaml:"compensation" json:"compensation"`
	Exclusions           ExclusionRules     `yaml:"exclusions,omitempty" json:"exclusions,omitempty"`
	MaxAgeDays           int                `yaml:"max_age_days,omitempty" json:"max_age_days,omitempty"`
	Sources              []string           `yaml:"sources,omitempty" json:"sources,omitempty"`
	BatchSize            int                `yaml:"batch_size" json:"batch_size"`
	RankingPriorities    []string           `yaml:"ranking_priorities,omitempty" json:"ranking_priorities,omitempty"`
}

type EmploymentPolicy struct {
	AllowedRelationships  []string `yaml:"allowed_relationships,omitempty" json:"allowed_relationships,omitempty"`
	ExcludedTypes         []string `yaml:"excluded_types,omitempty" json:"excluded_types,omitempty"`
	AllowConsultingDirect bool     `yaml:"allow_consulting_direct,omitempty" json:"allow_consulting_direct,omitempty"`
	NoPreference          bool     `yaml:"no_preference,omitempty" json:"no_preference,omitempty"`
}

type CompensationPolicy struct {
	Currency         string `yaml:"currency,omitempty" json:"currency,omitempty"`
	PayPeriod        string `yaml:"pay_period,omitempty" json:"pay_period,omitempty"` // annual, hourly
	BasePayFloor     *int   `yaml:"base_pay_floor,omitempty" json:"base_pay_floor,omitempty"`
	PreferredPay     *int   `yaml:"preferred_pay,omitempty" json:"preferred_pay,omitempty"`
	NoMinimum        bool   `yaml:"no_minimum,omitempty" json:"no_minimum,omitempty"`
	UnknownPayPolicy string `yaml:"unknown_pay_policy,omitempty" json:"unknown_pay_policy,omitempty"` // needs_verification, allow, reject
	IgnoreNonBase    bool   `yaml:"ignore_non_base,omitempty" json:"ignore_non_base,omitempty"`
}

type ExclusionRules struct {
	Companies []string `yaml:"companies,omitempty" json:"companies,omitempty"`
	Domains   []string `yaml:"domains,omitempty" json:"domains,omitempty"`
	Keywords  []string `yaml:"keywords,omitempty" json:"keywords,omitempty"`
}

type ExecutionConfig struct {
	InteractiveAgent      string               `yaml:"interactive_agent,omitempty" json:"interactive_agent,omitempty"`
	BrowserMode           string               `yaml:"browser_mode" json:"browser_mode"` // visible, disabled
	PermittedDestinations []string             `yaml:"permitted_destinations,omitempty" json:"permitted_destinations,omitempty"`
	DocumentHandling      DocumentHandling     `yaml:"document_handling,omitempty" json:"document_handling,omitempty"`
	ReviewPreferences     ReviewPreferences    `yaml:"review_preferences,omitempty" json:"review_preferences,omitempty"`
	BatchBudget           int                  `yaml:"batch_budget,omitempty" json:"batch_budget,omitempty"`
	DiscoveryCap          int                  `yaml:"discovery_cap,omitempty" json:"discovery_cap,omitempty"`
	RetentionDays         int                  `yaml:"retention_days,omitempty" json:"retention_days,omitempty"`
	OptionalIntegrations  OptionalIntegrations `yaml:"optional_integrations,omitempty" json:"optional_integrations,omitempty"`
	ManualSubmissionOnly  bool                 `yaml:"manual_submission_only" json:"manual_submission_only"`
	// LegacyAutoSubmit is parsed only so ValidateConfig can explicitly reject it.
	LegacyAutoSubmit bool `yaml:"auto_submit,omitempty" json:"auto_submit,omitempty"`
}

type DocumentHandling struct {
	PreferVerifiedPDF      bool `yaml:"prefer_verified_pdf" json:"prefer_verified_pdf"`
	AllowIsolatedTailoring bool `yaml:"allow_isolated_tailoring" json:"allow_isolated_tailoring"`
}

type ReviewPreferences struct {
	GroupEquivalentQuestions bool `yaml:"group_equivalent_questions" json:"group_equivalent_questions"`
	KeepBrowserOpen          bool `yaml:"keep_browser_open" json:"keep_browser_open"`
}

type OptionalIntegrations struct {
	HowlWriter bool `yaml:"howlwriter,omitempty" json:"howlwriter,omitempty"`
	HowlProof  bool `yaml:"howlproof,omitempty" json:"howlproof,omitempty"`
	HowlPlane  bool `yaml:"howlplane,omitempty" json:"howlplane,omitempty"`
}

type EvidenceSource struct {
	ID                 string            `yaml:"id" json:"id"`
	Kind               string            `yaml:"kind" json:"kind"` // pdf, text, mapped_json, portfolio_variants
	Path               string            `yaml:"path" json:"path"`
	ReadOnly           bool              `yaml:"read_only" json:"read_only"`
	VariantsPath       string            `yaml:"variants_path,omitempty" json:"variants_path,omitempty"`
	ReconciliationPath string            `yaml:"reconciliation_path,omitempty" json:"reconciliation_path,omitempty"`
	TailorScript       string            `yaml:"tailor_script,omitempty" json:"tailor_script,omitempty"`
	FieldMap           map[string]string `yaml:"field_map,omitempty" json:"field_map,omitempty"`
}

type ValidationIssue struct {
	Field  string `json:"field"`
	Issue  string `json:"issue"`
	Remedy string `json:"remedy"`
}

type ResolvedView struct {
	SchemaVersion  int            `json:"schema_version"`
	DataRoot       string         `json:"data_root"`
	ApplicantID    string         `json:"applicant_id"`
	Confirmed      bool           `json:"confirmed"`
	ActiveCampaign string         `json:"active_campaign"`
	Masked         bool           `json:"masked"`
	Sources        map[string]any `json:"sources"`
	Settings       map[string]any `json:"settings"`
}

type ExtractedFact struct {
	Field  string `json:"field"`
	Value  string `json:"value"`
	Source string `json:"source"`
	Line   int    `json:"line,omitempty"`
}

type LegacyPreview struct {
	SourceDir   string   `json:"source_dir"`
	TargetRoot  string   `json:"target_root"`
	ApplicantID string   `json:"applicant_id"`
	FoundFiles  []string `json:"found_files"`
	CopiedFiles []string `json:"copied_files,omitempty"`
	BackupDir   string   `json:"backup_dir,omitempty"`
	DryRun      bool     `json:"dry_run"`
}
