package eligibility

import (
	"testing"

	"github.com/howlcipher/Career_Agent_Core/pkg/workspace"
)

// All tests below use unrelated synthetic thresholds (92,000 floor, 108,000
// preferred) and fictional states (OH/CO) so zero private owner values appear.
func syntheticCampaign() workspace.CampaignConfig {
	floor := 92000
	pref := 108000
	return workspace.CampaignConfig{
		Name:                 "synthetic-eng",
		RoleFamilies:         []string{"Platform Engineer", "Developer Productivity Engineer", "Automation Engineer"},
		Keywords:             []string{"python", "internal tools", "automation", "ci/cd"},
		ResponsibilitySignal: []string{"build internal tools", "developer experience"},
		DeprioritizeSignals:  []string{"heavy on-call", "manual ticket triage"},
		Country:              "US",
		EligibleRegions:      []string{"OH"},
		WorkArrangement:      "remote_only",
		TravelPolicy:         "none",
		Employment: workspace.EmploymentPolicy{
			AllowedRelationships:  []string{"direct_w2"},
			ExcludedTypes:         []string{"staffing", "third_party", "temporary", "contract", "contract_to_hire", "freelance", "seasonal", "part_time", "internship", "c2c", "1099"},
			AllowConsultingDirect: true,
		},
		Compensation: workspace.CompensationPolicy{
			Currency:         "USD",
			PayPeriod:        "annual",
			BasePayFloor:     &floor,
			PreferredPay:     &pref,
			UnknownPayPolicy: "needs_verification",
			IgnoreNonBase:    true,
		},
		MaxAgeDays: 30,
		BatchSize:  10,
	}
}

func TestEvaluate_SyntheticCompensationBoundaries(t *testing.T) {
	camp := syntheticCampaign()
	base := Posting{
		Company:       "Example Co",
		Title:         "Platform Engineer",
		Source:        "greenhouse",
		Location:      "US Remote",
		RemoteClaimed: true,
		Description:   "Permanent full-time W-2 employee building internal tools and Python automation.",
	}
	cases := []struct {
		name        string
		salary      string
		wantVerdict string
		wantPref    bool
	}{
		{"below_floor", "$91,999 - $91,999", VerdictRejected, false},
		{"at_floor", "$92,000 - $104,000", VerdictQualified, false},
		{"above_floor_and_preferred", "$109,000 - $125,000", VerdictQualified, true},
		{"just_above_floor", "$92,001 - $102,000", VerdictQualified, false},
		{"crossing_floor", "$84,000 - $106,000", VerdictNeedsVerification, false},
		{"regional_below_despite_higher_coastal", "California/New York: $120,000 - $150,000; Ohio: $78,000 - $90,000", VerdictRejected, false},
		{"base_below_plus_bonus", "$88,000 base + $25,000 bonus", VerdictRejected, false},
		{"missing_pay", "", VerdictNeedsVerification, false},
		{"non_applicable_band_only", "California: $125,000 - $155,000", VerdictNeedsVerification, false},
		{"estimated_pay", "Estimated salary: $115,000 - $130,000 (Glassdoor est.)", VerdictNeedsVerification, false},
		{"hourly_without_annual_base", "$60/hr", VerdictNeedsVerification, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := base
			p.SalaryText = tc.salary
			got := Evaluate(p, camp, []string{"python", "internal tools"})
			if got.Verdict != tc.wantVerdict {
				t.Fatalf("salary=%q verdict=%s want=%s audits=%+v", tc.salary, got.Verdict, tc.wantVerdict, got.Audits)
			}
			if got.PreferredPayMet != tc.wantPref {
				t.Fatalf("salary=%q preferred=%v want=%v", tc.salary, got.PreferredPayMet, tc.wantPref)
			}
		})
	}
}

func mkPost(company, title, source, salary, desc string) Posting {
	return Posting{
		Company: company, Title: title, Source: source,
		Location: "US Remote", RemoteClaimed: true, SalaryText: salary, Description: desc,
	}
}

func TestEvaluate_EmploymentAndGeographyEdgeCases(t *testing.T) {
	camp := syntheticCampaign()
	cases := []struct {
		name        string
		posting     Posting
		wantVerdict string
	}{
		{
			name:        "consulting_firm_permanent_w2_allowed",
			posting:     mkPost("Northstar Consulting", "Automation Engineer", "lever", "$100,000 - $120,000", "Our consulting firm is hiring a permanent full-time W-2 employee for Python automation."),
			wantVerdict: VerdictQualified,
		},
		{
			name:        "staffing_placement_rejected",
			posting:     mkPost("QuickStaff", "Platform Engineer", "manual", "$100,000 - $120,000", "Staffing agency hiring on behalf of our client, contract-to-hire."),
			wantVerdict: VerdictRejected,
		},
		{
			name:        "hourly_pay_alone_does_not_infer_contract",
			posting:     mkPost("Acme", "Platform Engineer", "manual", "$65/hr", "Build internal tools and Python CI/CD automation."),
			wantVerdict: VerdictNeedsVerification,
		},
		{
			name:        "hybrid_rejected",
			posting:     mkPost("Acme", "Platform Engineer", "ashby", "$100,000 - $120,000", "Permanent full-time role. Hybrid, 2 days a week in office."),
			wantVerdict: VerdictRejected,
		},
		{
			name:        "state_exclusion_rejected",
			posting:     mkPost("Acme", "Platform Engineer", "greenhouse", "$100,000 - $120,000", "Permanent full-time remote US; excluding OH and NY."),
			wantVerdict: VerdictRejected,
		},
		{
			name:        "ambiguous_travel_needs_verification",
			posting:     mkPost("Acme", "Platform Engineer", "greenhouse", "$100,000 - $120,000", "Permanent full-time US remote. Occasional travel as needed for team offsites."),
			wantVerdict: VerdictNeedsVerification,
		},
		{
			name:        "missing_preferred_skill_still_qualified",
			posting:     mkPost("Acme", "Developer Productivity Engineer", "greenhouse", "$98,000 - $118,000", "Permanent full-time W-2 building internal tools and Python automation. Preferred: Rust experience."),
			wantVerdict: VerdictQualified,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Evaluate(tc.posting, camp, []string{"python", "internal tools"})
			if got.Verdict != tc.wantVerdict {
				t.Fatalf("%s: verdict=%s want=%s audits=%+v", tc.name, got.Verdict, tc.wantVerdict, got.Audits)
			}
		})
	}
}
