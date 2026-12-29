package submitter

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/howlcipher/Career_Agent_Core/pkg/answers"
	"github.com/howlcipher/Career_Agent_Core/pkg/config"
	"github.com/howlcipher/Career_Agent_Core/pkg/security"
	"github.com/mxschmitt/playwright-go"
)

const (
	InteractiveReadyForSubmission    = "READY_FOR_SUBMISSION"
	InteractiveNeedsHuman            = "NEEDS_HUMAN"
	InteractiveSubmissionUnconfirmed = "SUBMISSION_UNCONFIRMED"
)

var (
	ErrDestinationChanged = errors.New("destination URL changed during fill; stopped immediately")
	ErrSubmitBlocked      = errors.New("refused to activate a submit control")
)

// InteractiveFillPlan carries strictly authorized, non-submitting fill inputs.
// Final submission and verification-code fetching are structurally absent.
type InteractiveFillPlan struct {
	Page            playwright.Page
	ExpectedURL     string
	Filter          *security.QuarantineLayer
	CompanyName     string
	ATSName         string
	PII             *config.PII
	ApprovedAnswers map[string]string
	ResumePath      string
	CoverPath       string
	MaxPasses       int
}

type InteractiveFillReport struct {
	ATS                string   `json:"ats"`
	State              string   `json:"state"`
	EligibleTotal      int      `json:"eligible_total"`
	CorrectlyFilled    int      `json:"correctly_filled"`
	UnresolvedRequired int      `json:"unresolved_required"`
	UnresolvedOptional int      `json:"unresolved_optional"`
	VerifiedUploads    []string `json:"verified_uploads,omitempty"`
	PreservedUserEdits []string `json:"preserved_user_edits,omitempty"`
	BlockedSubmitCount int      `json:"blocked_submit_count"`
	DestinationChanged bool     `json:"destination_changed,omitempty"`
	QuarantineFlags    int      `json:"quarantine_flags"`
	FilledKeys         []string `json:"filled_keys,omitempty"`
	UnresolvedLabels   []string `json:"unresolved_labels,omitempty"`
	Errors             []string `json:"errors,omitempty"`
}

func slicesContains(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}

// DestinationMatches compares scheme+host+path strictly, ignoring fragments
// and tracking query parameters.
func DestinationMatches(expectedURL, currentURL string) bool {
	e, err1 := url.Parse(strings.TrimSpace(expectedURL))
	c, err2 := url.Parse(strings.TrimSpace(currentURL))
	if err1 != nil || err2 != nil || e.Host == "" || c.Host == "" {
		return false
	}
	ep := strings.TrimRight(e.Path, "/")
	cp := strings.TrimRight(c.Path, "/")
	return strings.EqualFold(e.Scheme, c.Scheme) && strings.EqualFold(e.Host, c.Host) && ep == cp
}

// IsDisguisedSubmitLabel reports whether text/aria/name/id signals a final
// submit action even when disguised as a non-submit button or div.
func IsDisguisedSubmitLabel(attrs string) bool {
	low := strings.ToLower(attrs)
	for _, tok := range []string{"submit application", "submit", "apply now", "send application", "finish application", "complete application", "final submit"} {
		if strings.Contains(low, tok) {
			return true
		}
	}
	return false
}

type domField struct {
	Key         string   `json:"key"`
	Label       string   `json:"label"`
	Tag         string   `json:"tag"`
	Type        string   `json:"type"`
	Name        string   `json:"name"`
	ID          string   `json:"id"`
	Placeholder string   `json:"placeholder"`
	Required    bool     `json:"required"`
	Value       string   `json:"value"`
	Checked     bool     `json:"checked"`
	Options     []string `json:"options"`
	Visible     bool     `json:"visible"`
	FileNames   []string `json:"file_names"`
}

const interactiveScanJS = `() => {
  const out = [];
  const labelFor = (el) => {
    const parts = [];
    if (el.id) {
      const lbl = document.querySelector('label[for="' + CSS.escape(el.id) + '"]');
      if (lbl) parts.push(lbl.innerText || lbl.textContent || '');
    }
    const wrap = el.closest('label');
    if (wrap) parts.push(wrap.innerText || wrap.textContent || '');
    if (el.getAttribute('aria-label')) parts.push(el.getAttribute('aria-label'));
    const alby = el.getAttribute('aria-labelledby');
    if (alby) {
      alby.split(/\s+/).forEach(id => {
        const ref = document.getElementById(id);
        if (ref) parts.push(ref.innerText || ref.textContent || '');
      });
    }
    if (el.getAttribute('data-qa')) parts.push(el.getAttribute('data-qa'));
    return parts.map(s => s.trim()).filter(Boolean).join(' ').replace(/\s+/g, ' ');
  };
  const els = document.querySelectorAll('input, textarea, select');
  let idx = 0;
  for (const el of els) {
    const type = (el.getAttribute('type') || '').toLowerCase();
    if (type === 'hidden' || type === 'submit' || type === 'button' || type === 'reset' || type === 'image') continue;
    const style = window.getComputedStyle(el);
    const visible = style.display !== 'none' && style.visibility !== 'hidden' && el.offsetParent !== null;
    if (!visible && type !== 'file') continue;
    if (el.disabled) continue;
    const id = el.id || '';
    const name = el.getAttribute('name') || '';
    const key = name || id || ('field_' + idx);
    idx++;
    const lbl = labelFor(el) || el.getAttribute('placeholder') || name || id;
    let opts = [];
    if (el.tagName === 'SELECT') {
      opts = Array.from(el.options).map(o => (o.text || o.value || '').trim()).filter(Boolean);
    }
    let files = [];
    if (type === 'file' && el.files) {
      files = Array.from(el.files).filter(f => f.size > 0).map(f => f.name);
    }
    out.push({
      key, label: lbl, tag: el.tagName.toLowerCase(), type: type || el.tagName.toLowerCase(),
      name, id, placeholder: el.getAttribute('placeholder') || '',
      required: !!el.required || el.getAttribute('aria-required') === 'true' || lbl.includes('*'),
      value: (el.value || '').toString(),
      checked: !!el.checked,
      options: opts,
      visible,
      file_names: files,
    });
  }
  return out;
}`

// LaunchInteractiveChromium launches Chromium, falling back to any cached
// Playwright browser executable under the user's cache directory.
func LaunchInteractiveChromium(pw *playwright.Playwright, headless bool) (playwright.Browser, error) {
	opts := playwright.BrowserTypeLaunchOptions{
		Headless: playwright.Bool(headless),
		Args:     []string{"--no-sandbox"},
	}
	browser, err := pw.Chromium.Launch(opts)
	if err == nil {
		return browser, nil
	}
	if home, hErr := os.UserHomeDir(); hErr == nil {
		matches, _ := filepath.Glob(filepath.Join(home, ".cache", "ms-playwright", "chromium-*", "chrome-linux64", "chrome"))
		if len(matches) > 0 {
			opts.ExecutablePath = playwright.String(matches[len(matches)-1])
			return pw.Chromium.Launch(opts)
		}
	}
	return nil, err
}

// InspectedField describes one control found on an employer form read-only.
type InspectedField struct {
	Key, Label, ControlType string
	Options                 []string
	Required                bool
}

// InspectInteractiveForm scans a live page read-only, never filling or clicking.
func InspectInteractiveForm(page playwright.Page, filter *security.QuarantineLayer) ([]InspectedField, int, error) {
	flags := 0
	if filter != nil {
		if html, err := page.Content(); err == nil {
			if err := filter.CheckPayload(html); err != nil {
				flags++
			}
		}
	}
	raw, err := scanInteractiveFields(page)
	if err != nil {
		return nil, flags, err
	}
	out := make([]InspectedField, 0, len(raw))
	for _, f := range raw {
		out = append(out, InspectedField{
			Key:         f.Key,
			Label:       f.Label,
			ControlType: f.Type,
			Options:     f.Options,
			Required:    f.Required,
		})
	}
	return out, flags, nil
}

func checkLiveDestination(plan InteractiveFillPlan, report *InteractiveFillReport) error {
	if plan.Page.IsClosed() {
		report.State = InteractiveSubmissionUnconfirmed
		return errors.New("browser closed before fill completed")
	}
	if plan.ExpectedURL != "" && !DestinationMatches(plan.ExpectedURL, plan.Page.URL()) {
		report.DestinationChanged = true
		report.Errors = append(report.Errors, ErrDestinationChanged.Error())
		return ErrDestinationChanged
	}
	return nil
}

// FillInteractiveApplication performs deterministic, non-submitting, multi-pass
// prefill with upload read-back, user-edit preservation, dynamic rerender
// recovery, hidden-submit blocking, and destination drift protection.
func FillInteractiveApplication(plan InteractiveFillPlan) (InteractiveFillReport, error) {
	report := InteractiveFillReport{ATS: plan.ATSName, State: InteractiveNeedsHuman}
	if plan.Page == nil {
		return report, errors.New("interactive fill requires a live page")
	}
	if err := checkLiveDestination(plan, &report); err != nil {
		return report, err
	}
	content, err := plan.Page.Content()
	if err != nil {
		report.State = InteractiveSubmissionUnconfirmed
		return report, err
	}
	if isDeadJobPage(content) {
		report.Errors = append(report.Errors, "posting appears expired or closed")
		return report, errors.New("posting expired")
	}
	if isCaptchaBlocked(plan.Page, content) {
		report.Errors = append(report.Errors, "captcha_blocked: routed to applicant")
		return report, ErrCaptchaBlocked
	}
	if hasPw, err := plan.Page.Evaluate(`() => Array.from(document.querySelectorAll('input[type="password"]')).some(el => el.offsetParent !== null)`); err == nil {
		if b, ok := hasPw.(bool); ok && b {
			report.Errors = append(report.Errors, "auth_required: login/account gate routed to applicant")
			return report, errors.New("auth_required")
		}
	}
	if plan.Filter != nil {
		if err := plan.Filter.CheckPayload(content); err != nil {
			report.QuarantineFlags++
		}
	}

	// Count/flag any hidden or disguised submit controls so we never touch them.
	if blocked, err := plan.Page.Evaluate(`() => {
		let c = 0;
		for (const el of document.querySelectorAll('button, input[type="submit"], [role="button"], a[data-submit], [data-qa*="submit" i]')) {
			const txt = ((el.innerText || el.value || el.getAttribute('aria-label') || el.getAttribute('data-qa') || '') + '').toLowerCase();
			if (txt.includes('submit') || txt.includes('apply') || txt.includes('send application') || el.getAttribute('type') === 'submit') c++;
		}
		return c;
	}`); err == nil {
		if n, ok := blocked.(int); ok {
			report.BlockedSubmitCount = n
		} else if f, ok := blocked.(float64); ok {
			report.BlockedSubmitCount = int(f)
		}
	}

	// Capture initial user-entered values before touching any control.
	initialFields, err := scanInteractiveFields(plan.Page)
	if err != nil {
		return report, err
	}
	userPrefilled := map[string]string{}
	for _, f := range initialFields {
		if f.Type != "file" && strings.TrimSpace(f.Value) != "" {
			userPrefilled[f.Key] = f.Value
		}
	}

	// Upload documents FIRST so ATS resume parsers finish before we fill & read back.
	if err := uploadInteractiveDocs(plan, &report); err != nil {
		report.Errors = append(report.Errors, err.Error())
		return report, err
	}
	time.Sleep(200 * time.Millisecond)

	maxPasses := plan.MaxPasses
	if maxPasses <= 0 {
		maxPasses = 3
	}
	for pass := 0; pass < maxPasses; pass++ {
		if err := checkLiveDestination(plan, &report); err != nil {
			return report, err
		}
		fields, err := scanInteractiveFields(plan.Page)
		if err != nil {
			report.State = InteractiveSubmissionUnconfirmed
			return report, err
		}
		progressed := false
		for _, f := range fields {
			if f.Type == "file" {
				continue
			}
			// Preserve user edits already present before fill began.
			if orig, existed := userPrefilled[f.Key]; existed && orig != "" && f.Value == orig {
				if !slicesContains(report.PreservedUserEdits, f.Key) {
					report.PreservedUserEdits = append(report.PreservedUserEdits, f.Key)
				}
				continue
			}
			want, eligible := resolveInteractiveValue(f, plan)
			if !eligible || strings.TrimSpace(want) == "" {
				continue
			}
			if interactiveValueMatches(f, want) {
				continue
			}
			if err := setInteractiveControl(plan.Page, f, want); err == nil {
				progressed = true
			}
		}
		if !progressed && pass > 0 {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}

	// Final read-back verification across every visible control.
	finalFields, err := scanInteractiveFields(plan.Page)
	if err != nil {
		report.State = InteractiveSubmissionUnconfirmed
		return report, err
	}
	for _, f := range finalFields {
		if f.Type == "file" {
			wantPath := pickUploadPathForField(f, plan)
			if wantPath != "" {
				report.EligibleTotal++
				wantName := filepath.Base(wantPath)
				if slicesContains(f.FileNames, wantName) {
					report.CorrectlyFilled++
				} else if f.Required {
					report.UnresolvedRequired++
					report.UnresolvedLabels = append(report.UnresolvedLabels, f.Label)
				}
			} else if f.Required && len(f.FileNames) == 0 {
				report.UnresolvedRequired++
				report.UnresolvedLabels = append(report.UnresolvedLabels, f.Label)
			}
			continue
		}
		want, eligible := resolveInteractiveValue(f, plan)
		if !eligible {
			if f.Required && strings.TrimSpace(f.Value) == "" && !f.Checked {
				report.UnresolvedRequired++
				report.UnresolvedLabels = append(report.UnresolvedLabels, f.Label)
			} else if !f.Required && strings.TrimSpace(f.Value) == "" {
				report.UnresolvedOptional++
			}
			continue
		}
		report.EligibleTotal++
		if orig, existed := userPrefilled[f.Key]; existed && orig != "" && f.Value == orig {
			report.CorrectlyFilled++
			continue
		}
		if interactiveValueMatches(f, want) {
			report.CorrectlyFilled++
			report.FilledKeys = append(report.FilledKeys, f.Key)
		} else if f.Required {
			report.UnresolvedRequired++
			report.UnresolvedLabels = append(report.UnresolvedLabels, f.Label)
		} else {
			report.UnresolvedOptional++
		}
	}

	if !plan.Page.IsClosed() && !report.DestinationChanged && len(report.Errors) == 0 && report.UnresolvedRequired == 0 {
		report.State = InteractiveReadyForSubmission
	}
	return report, nil
}

func scanInteractiveFields(page playwright.Page) ([]domField, error) {
	raw, err := page.Evaluate(interactiveScanJS)
	if err != nil || raw == nil {
		return nil, err
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var out []domField
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func uploadInteractiveDocs(plan InteractiveFillPlan, report *InteractiveFillReport) error {
	fields, err := scanInteractiveFields(plan.Page)
	if err != nil {
		return err
	}
	for _, f := range fields {
		if f.Type != "file" {
			continue
		}
		path := pickUploadPathForField(f, plan)
		if path == "" {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil || len(data) == 0 {
			return fmt.Errorf("upload document unreadable: %s", filepath.Base(path))
		}
		loc := locatorForField(plan.Page, f)
		name := filepath.Base(path)
		if err := loc.SetInputFiles([]playwright.InputFile{{Name: name, Buffer: data}}); err != nil {
			return fmt.Errorf("upload %s failed: %w", name, err)
		}
		if !verifyUploadedFile(loc, name) {
			return fmt.Errorf("upload verification failed for %s", name)
		}
		if !slicesContains(report.VerifiedUploads, name) {
			report.VerifiedUploads = append(report.VerifiedUploads, name)
		}
	}
	return nil
}

func pickUploadPathForField(f domField, plan InteractiveFillPlan) string {
	low := strings.ToLower(f.Label + " " + f.Name + " " + f.ID)
	if strings.Contains(low, "cover") && strings.Contains(low, "letter") {
		return plan.CoverPath
	}
	if strings.Contains(low, "resume") || strings.Contains(low, "cv") || f.Type == "file" {
		return plan.ResumePath
	}
	return ""
}

func resolveInteractiveValue(f domField, plan InteractiveFillPlan) (string, bool) {
	low := strings.ToLower(f.Label + " " + f.Name + " " + f.ID)
	// Never infer sensitive declarations, attestations, consent, EEO, salary, auth, or CAPTCHA.
	for _, sensitive := range []string{"signature", "attest", "certify", "consent", "gender", "race", "ethnicity", "veteran", "disability", "sexual orientation", "salary", "compensation", "password", "verification code", "otp", "captcha", "authorized to work", "sponsorship", "visa"} {
		if strings.Contains(low, sensitive) {
			return "", false
		}
	}
	if sens := answers.Classify(answers.Question{Key: f.Key, Prompt: f.Label, ControlType: f.Type, Options: f.Options, Required: f.Required, Company: plan.CompanyName}); sens == answers.Sensitive {
		return "", false
	}
	if plan.PII != nil {
		switch {
		case strings.Contains(low, "first name") || strings.Contains(low, "first_name") || f.Name == "first_name":
			return plan.PII.FirstName, plan.PII.FirstName != ""
		case strings.Contains(low, "last name") || strings.Contains(low, "last_name") || f.Name == "last_name":
			return plan.PII.LastName, plan.PII.LastName != ""
		case strings.Contains(low, "full name") || f.Name == "name":
			full := strings.TrimSpace(plan.PII.FirstName + " " + plan.PII.LastName)
			return full, full != ""
		case strings.Contains(low, "email") || f.Type == "email":
			return plan.PII.Email, plan.PII.Email != ""
		case strings.Contains(low, "phone") || f.Type == "tel":
			return plan.PII.Phone, plan.PII.Phone != ""
		case strings.Contains(low, "linkedin"):
			return plan.PII.Links.LinkedIn, plan.PII.Links.LinkedIn != ""
		case strings.Contains(low, "github"):
			return plan.PII.Links.GitHub, plan.PII.Links.GitHub != ""
		case strings.Contains(low, "portfolio") || strings.Contains(low, "website"):
			v := plan.PII.Links.Portfolio
			if v == "" {
				v = plan.PII.Links.Website
			}
			return v, v != ""
		case strings.Contains(low, "location") || f.Name == "location":
			loc := strings.TrimSpace(strings.Join(nonEmpty(plan.PII.City, plan.PII.State), ", "))
			return loc, loc != ""
		}
	}
	return answers.LookupReusableAnswer(plan.ApprovedAnswers, f.Key, f.Label)
}

func interactiveValueMatches(f domField, want string) bool {
	if f.Type == "checkbox" || f.Type == "radio" {
		wantTrue := strings.EqualFold(want, "yes") || strings.EqualFold(want, "true") || strings.EqualFold(want, f.Value)
		return f.Checked == wantTrue
	}
	return strings.EqualFold(strings.TrimSpace(f.Value), strings.TrimSpace(want))
}

func setInteractiveControl(page playwright.Page, f domField, want string) error {
	loc := locatorForField(page, f)
	switch f.Tag {
	case "select":
		_, err := loc.SelectOption(playwright.SelectOptionValues{Labels: &[]string{want}})
		if err != nil {
			_, err = loc.SelectOption(playwright.SelectOptionValues{Values: &[]string{want}})
		}
		return err
	default:
		if f.Type == "checkbox" || f.Type == "radio" {
			wantTrue := strings.EqualFold(want, "yes") || strings.EqualFold(want, "true") || strings.EqualFold(want, f.Value)
			if wantTrue && !f.Checked {
				return loc.Check()
			}
			if !wantTrue && f.Checked && f.Type == "checkbox" {
				return loc.Uncheck()
			}
			return nil
		}
		// Never press Enter on text inputs to avoid implicit form submission.
		if err := loc.Fill(want); err != nil {
			return err
		}
		_, _ = loc.Evaluate(`el => { el.dispatchEvent(new Event('change', { bubbles: true })); el.blur(); }`, nil)
		return nil
	}
}

func locatorForField(page playwright.Page, f domField) playwright.Locator {
	if f.ID != "" {
		return page.Locator("#" + escapeCSSID(f.ID)).First()
	}
	if f.Name != "" {
		if f.Type == "radio" && f.Value != "" {
			return page.Locator(fmt.Sprintf(`input[name=%q][value=%q]`, f.Name, f.Value)).First()
		}
		return page.Locator(fmt.Sprintf(`%s[name=%q]`, f.Tag, f.Name)).First()
	}
	return page.Locator(f.Tag).First()
}

func escapeCSSID(id string) string {
	return strings.NewReplacer(":", `\:`, ".", `\.`, "[", `\[`, "]", `\]`).Replace(id)
}

func nonEmpty(items ...string) []string {
	var out []string
	for _, s := range items {
		if strings.TrimSpace(s) != "" {
			out = append(out, strings.TrimSpace(s))
		}
	}
	return out
}
