package eligibility

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/howlcipher/Career_Agent_Core/pkg/workspace"
)

const (
	VerdictQualified         = "QUALIFIED"
	VerdictNeedsVerification = "NEEDS_VERIFICATION"
	VerdictRejected          = "REJECTED"
	RulePass                 = "PASS"
)

type Posting struct {
	Company        string   `json:"company"`
	Title          string   `json:"title"`
	URL            string   `json:"url"`
	Source         string   `json:"source"`
	Location       string   `json:"location"`
	Description    string   `json:"description"`
	EmploymentText string   `json:"employment_text,omitempty"`
	SalaryText     string   `json:"salary_text,omitempty"`
	CountryCodes   []string `json:"country_codes,omitempty"`
	RemoteClaimed  bool     `json:"remote_claimed,omitempty"`
	DirectApply    bool     `json:"direct_apply,omitempty"`
	PostedAt       string   `json:"posted_at,omitempty"`
	ObservedAt     string   `json:"observed_at,omitempty"`
}

type AuditEntry struct {
	Rule        string `json:"rule"`
	PostingText string `json:"posting_text"`
	Source      string `json:"source"`
	ObservedAt  string `json:"observed_at"`
	Outcome     string `json:"outcome"`
	Reason      string `json:"reason"`
}

type Result struct {
	Verdict           string       `json:"verdict"`
	Score             float64      `json:"score"`
	PreferredPayMet   bool         `json:"preferred_pay_met"`
	StrongestEvidence string       `json:"strongest_evidence"`
	BiggestHonestGap  string       `json:"biggest_honest_gap"`
	Audits            []AuditEntry `json:"audits"`
}

var (
	// Maps US state abbreviations (for safe explicit-code checks) to lowercase full names.
	usStates = map[string]string{
		"AL": "alabama", "AK": "alaska", "AZ": "arizona", "AR": "arkansas", "CA": "california",
		"CO": "colorado", "CT": "connecticut", "DE": "delaware", "FL": "florida", "GA": "georgia",
		"HI": "hawaii", "ID": "idaho", "IL": "illinois", "IN": "indiana", "IA": "iowa",
		"KS": "kansas", "KY": "kentucky", "LA": "louisiana", "ME": "maine", "MD": "maryland",
		"MA": "massachusetts", "MI": "michigan", "MN": "minnesota", "MS": "mississippi", "MO": "missouri",
		"MT": "montana", "NE": "nebraska", "NV": "nevada", "NH": "new hampshire", "NJ": "new jersey",
		"NM": "new mexico", "NY": "new york", "NC": "north carolina", "ND": "north dakota", "OH": "ohio",
		"OK": "oklahoma", "OR": "oregon", "PA": "pennsylvania", "RI": "rhode island", "SC": "south carolina",
		"SD": "south dakota", "TN": "tennessee", "TX": "texas", "UT": "utah", "VT": "vermont",
		"VA": "virginia", "WA": "washington", "WV": "west virginia", "WI": "wisconsin", "WY": "wyoming",
		"DC": "district of columbia",
	}

	annualMoneyRangeRe = regexp.MustCompile(`(?i)\$\s*([\d,]+(?:\.\d{1,2})?)\s*(k)?\s*(?:-|–|—|to)\s*\$\s*([\d,]+(?:\.\d{1,2})?)\s*(k)?`)
	annualMoneyOneRe   = regexp.MustCompile(`(?i)\$\s*([\d,]+(?:\.\d{1,2})?)\s*(k)?`)
	hourlyMoneyRe      = regexp.MustCompile(`(?i)\$\s*([\d,]+(?:\.\d{1,2})?)\s*(?:/\s*(?:hr|hour)|per\s+hour|hourly)`)
	travelPctRe        = regexp.MustCompile(`(?i)(\d{1,3})\s*%\s*travel|travel\s*(?:up\s*to\s*)?(\d{1,3})\s*%`)
	nonBaseSegmentRe   = regexp.MustCompile(`(?i)(?:plus|\+|with|and)\s+(?:\$[\d,]+k?\s*)?(?:bonus|equity|rsu|commission|ote|options|stock|target\s+bonus|variable)|(?:bonus|equity|rsu|commission|ote|total\s+comp(?:ensation)?|benefits)\s*[:\-]?\s*\$?[\d,]+k?`)
	estimateSignalRe   = regexp.MustCompile(`(?i)\b(?:estimated|estimate|est\.|glassdoor|levels\.fyi|ziprecruiter|indeed\s+est|salary\.com|projected)\b`)
	preferredLineRe    = regexp.MustCompile(`(?i)(?:preferred|nice\s+to\s+have|bonus\s+points|plus(?:es)?|desired)\s*[:\-]`)
)

// Evaluate applies deterministic hard constraints first (never overridable by
// ranking) and returns QUALIFIED, NEEDS_VERIFICATION, or REJECTED with a
// per-rule audit trail.
func Evaluate(p Posting, camp workspace.CampaignConfig, evidenceTerms []string) Result {
	obs := p.ObservedAt
	if obs == "" {
		obs = time.Now().UTC().Format(time.RFC3339)
	}
	res := Result{Verdict: VerdictQualified}
	add := func(rule, text, outcome, reason string) {
		if len(text) > 220 {
			text = text[:220]
		}
		res.Audits = append(res.Audits, AuditEntry{
			Rule:        rule,
			PostingText: strings.TrimSpace(text),
			Source:      p.Source,
			ObservedAt:  obs,
			Outcome:     outcome,
			Reason:      reason,
		})
	}

	// Company / domain / keyword exclusions.
	lowCompany := strings.ToLower(p.Company)
	lowURL := strings.ToLower(p.URL)
	for _, ex := range camp.Exclusions.Companies {
		if ex != "" && strings.Contains(lowCompany, strings.ToLower(ex)) {
			add("company_exclusion", p.Company, VerdictRejected, "excluded company: "+ex)
		}
	}
	for _, dom := range camp.Exclusions.Domains {
		if dom != "" && strings.Contains(lowURL, strings.ToLower(dom)) {
			add("domain_exclusion", p.URL, VerdictRejected, "excluded domain: "+dom)
		}
	}

	// Freshness check.
	if camp.MaxAgeDays > 0 && p.PostedAt != "" {
		if posted, err := parsePostingTime(p.PostedAt); err == nil {
			ageDays := time.Since(posted).Hours() / 24
			if ageDays > float64(camp.MaxAgeDays) {
				add("freshness", p.PostedAt, VerdictRejected, fmt.Sprintf("posting age %.0fd exceeds max_age_days %d", ageDays, camp.MaxAgeDays))
			}
		}
	}

	// Employment relationship & type.
	empOutcome, empText, empReason := checkEmployment(p, camp.Employment)
	add("employment", empText, empOutcome, empReason)

	// Geography, residency, remote, and travel.
	geoOutcome, geoText, geoReason := checkGeographyAndRemote(p, camp)
	add("geography_remote", geoText, geoOutcome, geoReason)

	travelOutcome, travelText, travelReason := checkTravel(p, camp)
	add("travel", travelText, travelOutcome, travelReason)

	// Base compensation floor (geographic band aware, base only).
	payOutcome, payText, payReason, prefMet := checkCompensation(p, camp)
	res.PreferredPayMet = prefMet
	add("compensation", payText, payOutcome, payReason)

	// Role / responsibility relevance (never rejects merely for missing preferred skills).
	roleOutcome, roleScore, roleText, roleReason := checkRoleMatch(p, camp)
	add("role_fit", roleText, roleOutcome, roleReason)

	// Aggregate hard verdicts: any REJECTED wins; else any NEEDS_VERIFICATION wins.
	for _, a := range res.Audits {
		if a.Outcome == VerdictRejected {
			res.Verdict = VerdictRejected
			break
		}
		if a.Outcome == VerdictNeedsVerification {
			res.Verdict = VerdictNeedsVerification
		}
	}

	// Ranking & honest gap (never overrides REJECTED or NEEDS_VERIFICATION).
	res.Score = computeRankScore(p, camp, roleScore, prefMet)
	res.StrongestEvidence, res.BiggestHonestGap = summarizeEvidenceAndGap(p, evidenceTerms)
	return res
}

func checkEmployment(p Posting, pol workspace.EmploymentPolicy) (string, string, string) {
	if pol.NoPreference {
		return RulePass, p.EmploymentText, "no employment-type restriction configured"
	}
	combined := strings.ToLower(p.Title + " " + p.EmploymentText + " " + p.Description)
	hasDirectW2 := hasAnyPhrase(combined, "direct hire", "direct-hire", "permanent", "full-time", "full time", "w-2", "w2 employee", "fte")
	hasStaffing := hasAnyPhrase(combined, "staffing agency", "staffing firm", "on behalf of our client", "our client is seeking", "third-party", "third party placement", "recruiting agency", "corp-to-corp", "c2c", "1099", "contract-to-hire", "contract to hire", "w2 contract", "temp-to-hire", "temporary position", "freelance", "seasonal role", "part-time", "part time", "internship", "intern ")
	hasContract := hasAnyPhrase(combined, "contract role", "contractor", "fixed-term contract", "6-month contract", "12-month contract")
	isConsulting := hasAnyPhrase(combined, "consulting firm", "consultancy", "consulting company")

	// Check configured explicit excluded types.
	excludedMap := map[string]bool{}
	for _, ex := range pol.ExcludedTypes {
		excludedMap[strings.ToLower(strings.TrimSpace(ex))] = true
	}
	if hasStaffing && (!isConsulting || !hasDirectW2 || !pol.AllowConsultingDirect || hasAnyPhrase(combined, "on behalf of our client", "c2c", "1099", "contract-to-hire", "contract to hire", "part-time", "part time", "internship", "freelance", "temporary", "seasonal")) {
		return VerdictRejected, snippetAround(combined, "contract", "staffing", "client", "1099", "c2c", "part-time", "intern", "temp", "freelance"), "excluded non-permanent or third-party employment arrangement"
	}
	if hasContract && (excludedMap["contract"] || excludedMap["temporary"]) && !hasDirectW2 {
		return VerdictRejected, snippetAround(combined, "contract"), "contract/temporary role excluded"
	}
	if isConsulting && hasDirectW2 && pol.AllowConsultingDirect {
		return RulePass, snippetAround(combined, "consulting", "permanent", "full-time", "full time"), "consulting company hiring permanent direct employee"
	}
	if hasDirectW2 {
		return RulePass, snippetAround(combined, "permanent", "full-time", "full time", "w-2", "w2", "direct"), "confirmed permanent full-time direct employment"
	}
	// Crucial: never infer employment type solely from a pay unit (e.g. hourly rate).
	if hourlyMoneyRe.MatchString(p.SalaryText + " " + p.Description) {
		return VerdictNeedsVerification, hourlyMoneyRe.FindString(p.SalaryText + " " + p.Description), "hourly pay unit alone does not establish employment type; verify permanent full-time W-2"
	}
	return VerdictNeedsVerification, p.EmploymentText, "employment type and direct W-2 relationship not explicitly confirmed"
}

func checkGeographyAndRemote(p Posting, camp workspace.CampaignConfig) (string, string, string) {
	combined := strings.ToLower(p.Location + " " + p.Description)
	if camp.WorkArrangement == "remote_only" {
		for _, bad := range []string{"hybrid", "on-site", "onsite", "in-office", "in office", "in the office", "return to office", "must relocate", "relocation required", "days per week in office", "days a week in office", "commuting distance"} {
			if hasAnyPhrase(combined, bad) {
				return VerdictRejected, snippetAround(combined, bad), "conflicts with remote_only: " + bad
			}
		}
		if !p.RemoteClaimed && !hasAnyPhrase(combined, "remote", "work from home", "distributed team") {
			return VerdictNeedsVerification, p.Location, "fully remote arrangement not explicitly confirmed"
		}
	}

	if camp.Country != "" && strings.EqualFold(camp.Country, "US") {
		if len(p.CountryCodes) > 0 {
			hasUS := false
			for _, c := range p.CountryCodes {
				if strings.EqualFold(c, "US") || strings.EqualFold(c, "USA") {
					hasUS = true
				}
			}
			if !hasUS {
				return VerdictRejected, strings.Join(p.CountryCodes, ","), "explicit country codes exclude US"
			}
		}
		for _, foreign := range []string{"outside the us", "outside us only", "canada only", "uk only", "emea only", "apac only", "latam only", "europe only", "india only", "must reside in canada", "must reside in the uk"} {
			if strings.Contains(combined, foreign) {
				return VerdictRejected, snippetAround(combined, foreign), "posting restricts eligibility outside target country"
			}
		}
	}

	if camp.RegionsNoPreference || len(camp.EligibleRegions) == 0 {
		return RulePass, p.Location, "region unrestricted or matched"
	}

	// Check explicit exclusion clauses for applicant's eligible regions (e.g. "excluding MI").
	for _, reg := range camp.EligibleRegions {
		code := strings.ToUpper(strings.TrimSpace(reg))
		name := usStates[code]
		for _, clause := range extractClauses(combined, "excluding", "except", "not eligible", "cannot hire", "unable to hire", "not available in", "excludes") {
			if mentionsRegion(clause, code, name) {
				return VerdictRejected, clause, fmt.Sprintf("posting excludes applicant region %s", code)
			}
		}
	}

	// Check explicit residency allowlists ("must reside in CA, NY, or TX").
	for _, clause := range extractClauses(combined, "must reside in", "must be located in", "residents of", "only hiring in", "eligible states:", "hiring in:") {
		mentioned := regionsInText(clause)
		if len(mentioned) == 0 {
			continue
		}
		if matchesAnyRegion(mentioned, camp.EligibleRegions) {
			return RulePass, clause, "applicant region included in explicit residency allowlist"
		}
		return VerdictRejected, clause, "posting residency allowlist excludes applicant regions"
	}

	if hasAnyPhrase(combined, "us remote", "remote - us", "remote, us", "anywhere in the us", "anywhere in the united states", "nationwide", "all 50 states", "u.s. remote", "united states remote", "remote (us)") {
		return RulePass, snippetAround(combined, "us remote", "remote - us", "nationwide", "all 50 states", "united states", "remote (us)"), "remote across the United States"
	}

	locRegions := regionsInText(strings.ToLower(p.Location))
	if len(locRegions) > 0 {
		if matchesAnyRegion(locRegions, camp.EligibleRegions) {
			return RulePass, p.Location, "posting location matches eligible region"
		}
		return VerdictNeedsVerification, p.Location, "posting lists other region(s); verify eligibility for applicant region"
	}

	return VerdictNeedsVerification, p.Location, "remote eligibility for applicant region not explicitly confirmed"
}

func checkTravel(p Posting, camp workspace.CampaignConfig) (string, string, string) {
	if camp.TravelPolicy == "no_preference" || camp.TravelPolicy == "any" {
		return RulePass, "", "no travel restriction"
	}
	combined := strings.ToLower(p.Description)
	if m := travelPctRe.FindStringSubmatch(combined); len(m) > 0 {
		raw := m[1]
		if raw == "" {
			raw = m[2]
		}
		if pct, err := strconv.Atoi(raw); err == nil {
			if camp.TravelPolicy == "none" && pct > 0 {
				return VerdictNeedsVerification, m[0], fmt.Sprintf("posting mentions %d%% travel; verify against travel_policy=none", pct)
			}
			if camp.MaxTravelPercent != nil && pct > *camp.MaxTravelPercent {
				return VerdictRejected, m[0], fmt.Sprintf("required travel %d%% exceeds max_travel_percent %d%%", pct, *camp.MaxTravelPercent)
			}
			return RulePass, m[0], "travel within policy"
		}
	}
	if hasAnyPhrase(combined, "occasional travel", "some travel", "travel required", "travel as needed", "frequent travel", "extensive travel") {
		if camp.TravelPolicy == "none" || camp.TravelPolicy == "limited" {
			return VerdictNeedsVerification, snippetAround(combined, "travel"), "ambiguous travel requirement; verify manually"
		}
	}
	return RulePass, "", "no conflicting travel requirement found"
}

type parsedBand struct {
	text    string
	min     int
	max     int
	regions []string
	generic bool
}

func checkCompensation(p Posting, camp workspace.CampaignConfig) (string, string, string, bool) {
	pol := camp.Compensation
	if pol.NoMinimum || pol.BasePayFloor == nil {
		return RulePass, p.SalaryText, "no minimum base-pay floor configured", false
	}
	floor := *pol.BasePayFloor
	raw := strings.TrimSpace(p.SalaryText)
	if raw == "" {
		raw = extractCompensationSection(p.Description)
	}
	if raw == "" {
		return unknownPayOutcome(pol.UnknownPayPolicy), "", "base salary missing from posting", false
	}
	if estimateSignalRe.MatchString(raw) {
		return VerdictNeedsVerification, raw, "estimated/third-party compensation cannot satisfy confirmed base-pay floor", false
	}

	// Guard against silently converting hourly pay into annual base pay.
	if strings.EqualFold(pol.PayPeriod, "annual") && hourlyMoneyRe.MatchString(raw) && !hasAnyPhrase(strings.ToLower(raw), "year", "annual", "salary", "base") {
		return VerdictNeedsVerification, raw, "hourly pay cannot be assumed full-time annual base salary", false
	}

	// Strip non-base components (bonus, equity, RSU, commission, OTE) before parsing.
	cleaned := raw
	if pol.IgnoreNonBase {
		cleaned = nonBaseSegmentRe.ReplaceAllString(cleaned, " ")
	}
	bands := parseSalaryBands(cleaned)
	if len(bands) == 0 {
		return unknownPayOutcome(pol.UnknownPayPolicy), raw, "could not verify a numeric base-pay figure", false
	}

	// Select the band applicable to applicant's eligible regions.
	selected, hasRegionalOnly := selectApplicableBand(bands, camp.EligibleRegions)
	if selected == nil {
		if hasRegionalOnly {
			return VerdictNeedsVerification, raw, "only non-applicable geographic pay band(s) listed; verify band for applicant region", false
		}
		return VerdictNeedsVerification, raw, "conflicting base-pay bands; verify applicable band manually", false
	}

	prefMet := pol.PreferredPay != nil && selected.min >= *pol.PreferredPay
	switch {
	case selected.min >= floor:
		return RulePass, selected.text, fmt.Sprintf("verified base min %d meets floor %d", selected.min, floor), prefMet
	case selected.max < floor:
		return VerdictRejected, selected.text, fmt.Sprintf("verified applicable base max %d is below floor %d", selected.max, floor), false
	default:
		return VerdictNeedsVerification, selected.text, fmt.Sprintf("applicable base range %d-%d crosses floor %d", selected.min, selected.max, floor), prefMet
	}
}

func unknownPayOutcome(policy string) string {
	switch strings.ToLower(policy) {
	case "allow":
		return RulePass
	case "reject":
		return VerdictRejected
	default:
		return VerdictNeedsVerification
	}
}

func extractCompensationSection(desc string) string {
	var hits []string
	for _, line := range strings.Split(desc, "\n") {
		low := strings.ToLower(line)
		if (strings.Contains(line, "$") || strings.Contains(low, "salary")) &&
			hasAnyPhrase(low, "salary", "base pay", "base compensation", "compensation", "pay range", "annual", "per year", "zone", "band") {
			hits = append(hits, strings.TrimSpace(line))
		}
	}
	return strings.Join(hits, "; ")
}

func parseSalaryBands(text string) []parsedBand {
	var bands []parsedBand
	segments := strings.FieldsFunc(text, func(r rune) bool { return r == ';' || r == '\n' })
	for _, seg := range segments {
		seg = strings.TrimSpace(seg)
		if seg == "" || !strings.Contains(seg, "$") {
			continue
		}
		regs := regionsInText(strings.ToLower(seg))
		generic := hasAnyPhrase(strings.ToLower(seg), "rest of us", "rest of u.s.", "all other states", "national", "other locations", "zone c", "other us", "standard band")
		if m := annualMoneyRangeRe.FindStringSubmatch(seg); len(m) > 0 {
			lo, hi := parseAmount(m[1], m[2]), parseAmount(m[3], m[4])
			if lo >= 10000 && hi >= lo {
				bands = append(bands, parsedBand{text: seg, min: lo, max: hi, regions: regs, generic: generic})
				continue
			}
		}
		if m := annualMoneyOneRe.FindStringSubmatch(seg); len(m) > 0 {
			amt := parseAmount(m[1], m[2])
			if amt >= 10000 {
				bands = append(bands, parsedBand{text: seg, min: amt, max: amt, regions: regs, generic: generic})
			}
		}
	}
	return bands
}

func parseAmount(raw, kSuffix string) int {
	clean := strings.ReplaceAll(raw, ",", "")
	val, err := strconv.ParseFloat(clean, 64)
	if err != nil {
		return 0
	}
	if strings.EqualFold(kSuffix, "k") || (val < 1000 && val >= 20 && strings.Contains(clean, ".")) {
		val *= 1000
	}
	return int(val + 0.5)
}

func selectApplicableBand(bands []parsedBand, eligibleRegions []string) (*parsedBand, bool) {
	if len(bands) == 1 {
		b := bands[0]
		if len(b.regions) > 0 && len(eligibleRegions) > 0 && !matchesAnyRegion(b.regions, eligibleRegions) && !b.generic {
			return nil, true
		}
		return &b, false
	}
	var matched []parsedBand
	var generic []parsedBand
	anyRegional := false
	for _, b := range bands {
		if len(b.regions) > 0 {
			anyRegional = true
			if matchesAnyRegion(b.regions, eligibleRegions) {
				matched = append(matched, b)
			}
		}
		if b.generic {
			generic = append(generic, b)
		}
	}
	if len(matched) == 1 {
		return &matched[0], false
	}
	if len(matched) > 1 {
		return nil, false // conflicting matching bands
	}
	if len(generic) == 1 {
		return &generic[0], false
	}
	if anyRegional {
		return nil, true
	}
	return nil, false // conflicting non-regional bands
}

func checkRoleMatch(p Posting, camp workspace.CampaignConfig) (string, float64, string, string) {
	titleLow := strings.ToLower(p.Title)
	descLow := strings.ToLower(p.Description)
	score := 0.0
	var matched []string
	for _, rf := range append(append([]string(nil), camp.RoleFamilies...), camp.RelatedTitles...) {
		l := strings.ToLower(strings.TrimSpace(rf))
		if l != "" && strings.Contains(titleLow, l) {
			score += 35
			matched = append(matched, rf)
		} else if l != "" && strings.Contains(descLow, l) {
			score += 15
			matched = append(matched, rf)
		}
	}
	for _, kw := range append(append([]string(nil), camp.Keywords...), camp.ResponsibilitySignal...) {
		l := strings.ToLower(strings.TrimSpace(kw))
		if l != "" && (strings.Contains(titleLow, l) || strings.Contains(descLow, l)) {
			score += 8
			matched = append(matched, kw)
		}
	}
	for _, dep := range camp.DeprioritizeSignals {
		l := strings.ToLower(strings.TrimSpace(dep))
		if l != "" && strings.Contains(descLow, l) {
			score -= 10
		}
	}
	if score <= 0 && (len(camp.RoleFamilies) > 0 || len(camp.Keywords) > 0) {
		return VerdictRejected, 0, p.Title, "neither role title nor responsibilities match campaign priorities"
	}
	if score > 100 {
		score = 100
	}
	if score < 0 {
		score = 0
	}
	return RulePass, score, p.Title, "matched signals: " + strings.Join(dedupe(matched, 5), ", ")
}

func computeRankScore(p Posting, camp workspace.CampaignConfig, roleScore float64, prefMet bool) float64 {
	s := roleScore
	if prefMet {
		s += 15
	}
	if p.DirectApply {
		s += 8
	}
	if p.PostedAt != "" {
		if t, err := parsePostingTime(p.PostedAt); err == nil {
			days := time.Since(t).Hours() / 24
			if days <= 7 {
				s += 5
			}
		}
	}
	return s
}

func summarizeEvidenceAndGap(p Posting, evidenceTerms []string) (string, string) {
	descLow := strings.ToLower(p.Description)
	var strong []string
	for _, term := range evidenceTerms {
		lt := strings.ToLower(strings.TrimSpace(term))
		if len(lt) >= 3 && strings.Contains(descLow, lt) {
			strong = append(strong, term)
		}
	}
	strongest := "Review canonical evidence against role responsibilities"
	if len(strong) > 0 {
		strongest = "Matched evidence terms: " + strings.Join(dedupe(strong, 5), ", ")
	}
	gap := "No obvious missing preferred requirement identified automatically"
	for _, line := range strings.Split(p.Description, "\n") {
		if preferredLineRe.MatchString(line) {
			gap = "Verify preferred/unmatched requirement: " + strings.TrimSpace(line)
			break
		}
	}
	return strongest, gap
}

func parsePostingTime(raw string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339, "2006-01-02", "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, strings.TrimSpace(raw)); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unparsed time %q", raw)
}

func hasAnyPhrase(text string, phrases ...string) bool {
	padded := " " + text + " "
	for _, p := range phrases {
		if strings.Contains(padded, p) {
			return true
		}
	}
	return false
}

func snippetAround(text string, needles ...string) string {
	for _, n := range needles {
		if idx := strings.Index(text, n); idx >= 0 {
			start := idx - 25
			if start < 0 {
				start = 0
			}
			end := idx + len(n) + 45
			if end > len(text) {
				end = len(text)
			}
			return strings.TrimSpace(text[start:end])
		}
	}
	return ""
}

func extractClauses(text string, markers ...string) []string {
	var out []string
	for _, seg := range strings.FieldsFunc(text, func(r rune) bool { return r == ';' || r == '\n' || r == '.' }) {
		seg = strings.TrimSpace(seg)
		for _, m := range markers {
			if strings.Contains(seg, m) {
				out = append(out, seg)
				break
			}
		}
	}
	return out
}

func mentionsRegion(clause, code, fullName string) bool {
	if fullName != "" && strings.Contains(clause, fullName) {
		return true
	}
	// Check 2-letter code only at word boundaries and avoiding common English collisions ("in", "me", "or", "hi").
	if code == "" {
		return false
	}
	re := regexp.MustCompile(`(?:^|[\s,;/(:])` + regexp.QuoteMeta(strings.ToLower(code)) + `(?:$|[\s,;/)).:])`)
	ambiguous := map[string]bool{"IN": true, "ME": true, "OR": true, "HI": true, "OK": true, "ID": true, "DE": true, "OH": false}
	if ambiguous[code] {
		return fullName != "" && strings.Contains(clause, fullName)
	}
	return re.MatchString(clause)
}

func regionsInText(lowerText string) []string {
	var found []string
	seen := map[string]bool{}
	for code, name := range usStates {
		if mentionsRegion(lowerText, code, name) && !seen[code] {
			seen[code] = true
			found = append(found, code)
		}
	}
	return found
}

func matchesAnyRegion(found, eligible []string) bool {
	set := map[string]bool{}
	for _, e := range eligible {
		set[strings.ToUpper(strings.TrimSpace(e))] = true
	}
	for _, f := range found {
		if set[strings.ToUpper(strings.TrimSpace(f))] {
			return true
		}
	}
	return false
}

func dedupe(in []string, limit int) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}
