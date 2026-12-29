package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/howlcipher/Career_Agent_Core/pkg/config"
	"github.com/howlcipher/Career_Agent_Core/pkg/eligibility"
	"github.com/howlcipher/Career_Agent_Core/pkg/evidence"
	"github.com/howlcipher/Career_Agent_Core/pkg/security"
	"github.com/howlcipher/Career_Agent_Core/pkg/submitter"
	"github.com/howlcipher/Career_Agent_Core/pkg/workflow"
	"github.com/howlcipher/Career_Agent_Core/pkg/workspace"
	"github.com/mxschmitt/playwright-go"
	"gopkg.in/yaml.v3"
)

const cliVersion = "1.0.0"

// career-agent is the zero-inference interactive-agent CLI. It intentionally
// never imports pkg/mcp or any LLM/embedding client.
func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "career-agent error: %v\n", err)
		os.Exit(1)
	}
}

func emit(asJSON bool, payload any, text string) error {
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(payload)
	}
	fmt.Println(text)
	return nil
}

type commonFlags struct {
	dataRoot  string
	applicant string
	asJSON    bool
}

func bindCommon(fs *flag.FlagSet) *commonFlags {
	c := &commonFlags{}
	fs.StringVar(&c.dataRoot, "data-root", "", "isolated data root (defaults to CAREER_AGENT_DATA_ROOT or XDG data home)")
	fs.StringVar(&c.applicant, "applicant", "", "applicant identifier")
	fs.BoolVar(&c.asJSON, "json", false, "emit versioned JSON output")
	return c
}

func parseAndResolveRoot(fs *flag.FlagSet, cf *commonFlags, args []string) (string, error) {
	if err := fs.Parse(args); err != nil {
		return "", err
	}
	return workspace.ResolveDataRoot(cf.dataRoot)
}

func withStore(name string, args []string, requireConfirmed, lock bool, setup func(*flag.FlagSet), fn func(*commonFlags, *workflow.Store) error) error {
	return withRoot(name, args, setup, func(cf *commonFlags, root string) error {
		store, err := workflow.OpenStore(root, cf.applicant, requireConfirmed)
		if err != nil {
			return err
		}
		defer store.Close()
		if lock {
			l, err := workspace.AcquireSessionLock(store.Paths)
			if err != nil {
				return err
			}
			defer l.Release()
		}
		return fn(cf, store)
	})
}

func loadFirstSnapshot(cfg *workspace.Config) (*evidence.SourceSnapshot, error) {
	if len(cfg.EvidenceSources) == 0 {
		return nil, nil
	}
	return evidence.LoadSnapshot(cfg.EvidenceSources[0])
}

func run(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("missing subcommand")
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "interop":
		return emit(true, map[string]any{
			"schema": "howl.interop/v1", "name": "career-agent", "version": cliVersion,
			"zero_inference": true, "manual_submit_only": true,
			"commands": []string{
				"interop", "init", "template", "config", "migrate-legacy", "export",
				"delete-applicant", "discover", "import", "inspect", "work", "packet",
				"answers", "approve", "prefill", "confirm", "status", "resume",
				"reconcile-evidence", "metrics",
			},
			"integrations": workspace.OptionalIntegrationStatus(),
		}, "")
	case "init":
		return cmdInit(rest)
	case "template":
		return cmdTemplate(rest)
	case "config":
		return cmdConfig(rest)
	case "migrate-legacy":
		return cmdMigrateLegacy(rest)
	case "export":
		return cmdExport(rest)
	case "delete-applicant":
		return cmdDelete(rest)
	case "discover":
		return cmdDiscover(rest)
	case "import":
		return cmdImport(rest)
	case "inspect":
		return cmdInspect(rest)
	case "work":
		return cmdWork(rest)
	case "packet":
		return cmdPacket(rest)
	case "answers":
		return cmdAnswers(rest)
	case "approve":
		return cmdApprove(rest)
	case "prefill":
		return cmdPrefill(rest)
	case "confirm":
		return cmdConfirm(rest)
	case "status", "resume", "metrics":
		return cmdFunnel(cmd, rest)
	case "reconcile-evidence":
		return cmdReconcile(rest)
	case "help", "-h", "--help":
		fmt.Println("usage: career-agent <command> [flags]  (run 'career-agent interop' for machine contract)")
		return nil
	default:
		return fmt.Errorf("unknown subcommand %q", cmd)
	}
}

func withPage(targetURL string, headless bool, fn func(playwright.Page) error) error {
	pw, err := playwright.Run()
	if err != nil {
		return fmt.Errorf("start playwright: %w", err)
	}
	defer pw.Stop()
	browser, err := submitter.LaunchInteractiveChromium(pw, headless)
	if err != nil {
		return fmt.Errorf("launch browser: %w", err)
	}
	defer browser.Close()
	page, err := browser.NewPage()
	if err != nil {
		return err
	}
	if _, err := page.Goto(targetURL); err != nil {
		return err
	}
	return fn(page)
}

func withRoot(name string, args []string, setup func(*flag.FlagSet), fn func(*commonFlags, string) error) error {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	cf := bindCommon(fs)
	if setup != nil {
		setup(fs)
	}
	root, err := parseAndResolveRoot(fs, cf, args)
	if err != nil {
		return err
	}
	return fn(cf, root)
}

func cmdInit(args []string) error {
	var resume, campaign string
	var confirm bool
	return withRoot("init", args, func(fs *flag.FlagSet) {
		fs.StringVar(&resume, "resume", "", "path to approved PDF or text resume")
		fs.StringVar(&campaign, "campaign", "default", "initial campaign name")
		fs.BoolVar(&confirm, "confirm", false, "confirm extracted profile facts immediately")
	}, func(cf *commonFlags, root string) error {
		cfg, facts, err := workspace.InitFromResume(root, cf.applicant, resume, campaign, confirm)
		if err != nil {
			return err
		}
		paths, _ := workspace.PathsFor(root, cf.applicant)
		return emit(cf.asJSON, map[string]any{
			"schema": "career_agent.init/v1", "applicant_id": cfg.Applicant.ID,
			"config_path": paths.ConfigPath, "confirmed": cfg.Applicant.Confirmed,
			"extracted_facts": facts,
			"next_step":       "Review extracted facts in config.yaml, set applicant.confirmed: true, then run 'career-agent config validate'.",
		}, fmt.Sprintf("Initialized %q at %s (confirmed=%v, extracted=%d facts)", cfg.Applicant.ID, paths.ConfigPath, cfg.Applicant.Confirmed, len(facts)))
	})
}

func cmdTemplate(args []string) error {
	if len(args) == 0 || args[0] != "export" {
		return fmt.Errorf("usage: career-agent template export --out <path>")
	}
	fs := flag.NewFlagSet("template export", flag.ContinueOnError)
	outPath := fs.String("out", "config.example.yaml", "output template path")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	raw, err := yaml.Marshal(workspace.BlankTemplate())
	if err != nil {
		return err
	}
	return os.WriteFile(*outPath, raw, 0644)
}

func cmdConfig(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: career-agent config <show|validate> [flags]")
	}
	sub := args[0]
	var unmask bool
	return withRoot("config "+sub, args[1:], func(fs *flag.FlagSet) {
		fs.BoolVar(&unmask, "unmask", false, "show unmasked contact details and compensation floor locally")
	}, func(cf *commonFlags, root string) error {
		paths, err := workspace.PathsFor(root, cf.applicant)
		if err != nil {
			return err
		}
		cfg, err := workspace.LoadConfig(paths.ConfigPath)
		if err != nil {
			return err
		}
		if sub == "validate" {
			issues := workspace.ValidateConfig(cfg, cf.applicant, true)
			_ = emit(cf.asJSON, map[string]any{"schema": "career_agent.config_validation/v1", "applicant_id": cf.applicant, "valid": len(issues) == 0, "issues": issues}, fmt.Sprintf("valid=%v issues=%d", len(issues) == 0, len(issues)))
			if len(issues) > 0 {
				return fmt.Errorf("configuration has %d validation issue(s)", len(issues))
			}
			return nil
		}
		if sub == "show" {
			view := workspace.ResolveConfigView(cfg, root, !unmask)
			return emit(cf.asJSON, view, fmt.Sprintf("applicant=%s campaign=%s confirmed=%v masked=%v", view.ApplicantID, view.ActiveCampaign, view.Confirmed, view.Masked))
		}
		return fmt.Errorf("unknown config subcommand %q", sub)
	})
}

func cmdMigrateLegacy(args []string) error {
	var from string
	var confirm bool
	return withRoot("migrate-legacy", args, func(fs *flag.FlagSet) {
		fs.StringVar(&from, "from", ".", "legacy checkout directory")
		fs.BoolVar(&confirm, "confirm", false, "apply backup + non-destructive copy into isolated applicant root")
	}, func(cf *commonFlags, root string) error {
		var preview workspace.LegacyPreview
		var err error
		if confirm {
			preview, err = workspace.ApplyLegacyMigration(from, root, cf.applicant, true)
		} else {
			preview, err = workspace.PreviewLegacyMigration(from, root, cf.applicant)
		}
		if err != nil {
			return err
		}
		return emit(cf.asJSON, preview, fmt.Sprintf("dry_run=%v found=%d copied=%d backup=%s", preview.DryRun, len(preview.FoundFiles), len(preview.CopiedFiles), preview.BackupDir))
	})
}

func cmdExport(args []string) error {
	var out string
	return withStore("export", args, false, false, func(fs *flag.FlagSet) {
		fs.StringVar(&out, "out", "", "output JSON path")
	}, func(cf *commonFlags, store *workflow.Store) error {
		if out == "" {
			return fmt.Errorf("--out is required")
		}
		if err := workspace.ExportRedacted(store.Paths.DataRoot, store.Config.Applicant.ID, out); err != nil {
			return err
		}
		return emit(cf.asJSON, map[string]any{"exported": out, "redacted": true}, "Wrote redacted export to "+out)
	})
}

func cmdDelete(args []string) error {
	var confirm bool
	return withRoot("delete-applicant", args, func(fs *flag.FlagSet) {
		fs.BoolVar(&confirm, "confirm", false, "permanently delete applicant isolated root")
	}, func(cf *commonFlags, root string) error {
		if err := workspace.DeleteApplicant(root, cf.applicant, confirm); err != nil {
			return err
		}
		return emit(cf.asJSON, map[string]any{"deleted": cf.applicant}, "Deleted applicant "+cf.applicant)
	})
}

func screenAndEmit(cf *commonFlags, store *workflow.Store, postings []eligibility.Posting, sourceStatus map[string]string) error {
	snap, _ := loadFirstSnapshot(store.Config)
	sum, err := store.ImportAndScreen(postings, snap)
	if err != nil {
		return err
	}
	var payload any = sum
	if sourceStatus != nil {
		payload = map[string]any{"schema": "career_agent.discover/v1", "sources": sourceStatus, "screen_result": sum}
	}
	return emit(cf.asJSON, payload, fmt.Sprintf("imported=%d qualified=%d needs_verification=%d rejected=%d dupes=%d", sum.Imported, sum.Qualified, sum.NeedsVerification, sum.Rejected, sum.DuplicatesSkipped))
}

func cmdDiscover(args []string) error {
	var boards string
	return withStore("discover", args, true, true, func(fs *flag.FlagSet) {
		fs.StringVar(&boards, "boards", "", "comma-separated provider:slug list")
	}, func(cf *commonFlags, store *workflow.Store) error {
		var all []eligibility.Posting
		sourceStatus := map[string]string{}
		for _, spec := range strings.Split(boards, ",") {
			spec = strings.TrimSpace(spec)
			if spec == "" {
				continue
			}
			prov, slug, ok := strings.Cut(spec, ":")
			if !ok {
				sourceStatus[spec] = "error: expected provider:slug"
				continue
			}
			var res eligibility.SourceFetchResult
			switch strings.ToLower(prov) {
			case "greenhouse":
				res = eligibility.FetchGreenhouseBoard(nil, slug)
			case "lever":
				res = eligibility.FetchLeverBoard(nil, slug)
			case "ashby":
				res = eligibility.FetchAshbyBoard(nil, slug)
			default:
				sourceStatus[spec] = "error: unsupported provider"
				continue
			}
			if res.Error != "" {
				sourceStatus[res.Source] = "failed: " + res.Error
				continue
			}
			sourceStatus[res.Source] = fmt.Sprintf("ok (%d postings)", len(res.Postings))
			all = append(all, res.Postings...)
		}
		return screenAndEmit(cf, store, all, sourceStatus)
	})
}

func cmdImport(args []string) error {
	var file string
	return withStore("import", args, true, true, func(fs *flag.FlagSet) {
		fs.StringVar(&file, "file", "", "JSON file with one posting object or array")
	}, func(cf *commonFlags, store *workflow.Store) error {
		if file == "" {
			return fmt.Errorf("--file is required")
		}
		postings, err := eligibility.ImportPostingsFile(file)
		if err != nil {
			return err
		}
		return screenAndEmit(cf, store, postings, nil)
	})
}

func cmdInspect(args []string) error {
	var jobID, targetURL string
	var headless bool
	return withStore("inspect", args, true, false, func(fs *flag.FlagSet) {
		fs.StringVar(&jobID, "job", "", "job id (uses canonical URL)")
		fs.StringVar(&targetURL, "url", "", "explicit permitted URL to inspect read-only")
		fs.BoolVar(&headless, "headless", true, "run read-only inspection headlessly")
	}, func(cf *commonFlags, store *workflow.Store) error {
		if targetURL == "" && jobID != "" {
			j, err := store.GetJob(jobID)
			if err != nil {
				return err
			}
			targetURL = j.CanonicalURL
		}
		if targetURL == "" {
			return fmt.Errorf("--job or --url is required")
		}
		var fields []submitter.InspectedField
		var flags int
		err := withPage(targetURL, headless, func(page playwright.Page) error {
			var scanErr error
			fields, flags, scanErr = submitter.InspectInteractiveForm(page, security.NewQuarantineLayer())
			return scanErr
		})
		if err != nil {
			return err
		}
		return emit(cf.asJSON, map[string]any{"schema": "career_agent.inspect/v1", "url": targetURL, "fields": fields, "quarantine_flags": flags}, fmt.Sprintf("fields=%d quarantine_flags=%d", len(fields), flags))
	})
}

func cmdWork(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: career-agent work <next|submit> [flags]")
	}
	sub := args[0]
	var stage, itemID, respFile string
	return withStore("work "+sub, args[1:], true, false, func(fs *flag.FlagSet) {
		fs.StringVar(&stage, "stage", "draft_answers", "work item stage")
		fs.StringVar(&itemID, "item", "", "work item id for submit")
		fs.StringVar(&respFile, "response", "", "path to JSON response for submit")
	}, func(cf *commonFlags, store *workflow.Store) error {
		snap, _ := loadFirstSnapshot(store.Config)
		if sub == "next" {
			item, err := store.WorkNext(stage, snap)
			if err != nil {
				return err
			}
			return emit(cf.asJSON, map[string]any{"schema": "career_agent.work_item/v1", "item": item}, fmt.Sprintf("item=%v", item))
		}
		if sub == "submit" {
			if itemID == "" || respFile == "" {
				return fmt.Errorf("--item and --response are required")
			}
			raw, err := os.ReadFile(respFile)
			if err != nil {
				return err
			}
			if err := store.WorkSubmit(itemID, raw, snap); err != nil {
				return err
			}
			return emit(cf.asJSON, map[string]any{"accepted": true, "item_id": itemID}, "Accepted response for "+itemID)
		}
		return fmt.Errorf("unknown work subcommand %q", sub)
	})
}

func loadJSONFile(path string, dst any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}

func cmdPacket(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: career-agent packet <build|show> [flags]")
	}
	sub := args[0]
	var jobID, fieldsFile, draftsFile string
	return withStore("packet "+sub, args[1:], true, false, func(fs *flag.FlagSet) {
		fs.StringVar(&jobID, "job", "", "job id")
		fs.StringVar(&fieldsFile, "fields", "", "optional JSON array of FormFieldSpec")
		fs.StringVar(&draftsFile, "drafts", "", "optional JSON map of field_key->draft")
	}, func(cf *commonFlags, store *workflow.Store) error {
		if jobID == "" {
			return fmt.Errorf("--job is required")
		}
		if sub == "show" {
			pkt, err := store.LoadPacket(jobID)
			if err != nil {
				return err
			}
			return emit(cf.asJSON, pkt, fmt.Sprintf("job=%s resume=%s tailored=%v errors=%d", pkt.JobID, pkt.ResumeID, pkt.Tailored, len(pkt.ValidationErrors)))
		}
		if sub == "build" {
			var fields []workflow.FormFieldSpec
			if fieldsFile != "" {
				if err := loadJSONFile(fieldsFile, &fields); err != nil {
					return err
				}
			}
			var drafts map[string]string
			if draftsFile != "" {
				if err := loadJSONFile(draftsFile, &drafts); err != nil {
					return err
				}
			}
			snap, _ := loadFirstSnapshot(store.Config)
			pkt, err := store.BuildPacket(jobID, fields, "", drafts, snap)
			if err != nil {
				return err
			}
			return emit(cf.asJSON, pkt, fmt.Sprintf("PREPARED job=%s resume=%s tailored=%v", pkt.JobID, pkt.ResumeID, pkt.Tailored))
		}
		return fmt.Errorf("unknown packet subcommand %q", sub)
	})
}

func cmdAnswers(args []string) error {
	if len(args) == 0 || args[0] != "approve" {
		return fmt.Errorf("usage: career-agent answers approve --key <group_key> --value <answer>")
	}
	var key, val string
	return withStore("answers approve", args[1:], true, true, func(fs *flag.FlagSet) {
		fs.StringVar(&key, "key", "", "question key or label")
		fs.StringVar(&val, "value", "", "approved reusable answer value")
	}, func(cf *commonFlags, store *workflow.Store) error {
		if strings.TrimSpace(key) == "" || strings.TrimSpace(val) == "" {
			return fmt.Errorf("--key and --value are required")
		}
		if store.Config.Applicant.ReusableAnswers == nil {
			store.Config.Applicant.ReusableAnswers = map[string]string{}
		}
		store.Config.Applicant.ReusableAnswers[key] = val
		if err := workspace.SaveConfig(store.Paths.ConfigPath, store.Config); err != nil {
			return err
		}
		return emit(cf.asJSON, map[string]any{"saved_key": key, "applicant_id": store.Config.Applicant.ID}, "Saved approved reusable answer for "+key)
	})
}

func cmdApprove(args []string) error {
	if len(args) == 0 || args[0] != "batch" {
		return fmt.Errorf("usage: career-agent approve batch --jobs id1,id2 [--grant]")
	}
	var jobsCSV string
	var grant bool
	return withStore("approve batch", args[1:], true, true, func(fs *flag.FlagSet) {
		fs.StringVar(&jobsCSV, "jobs", "", "comma-separated prepared job IDs")
		fs.BoolVar(&grant, "grant", false, "explicitly authorize prefill for the enumerated batch")
	}, func(cf *commonFlags, store *workflow.Store) error {
		var ids []string
		for _, s := range strings.Split(jobsCSV, ",") {
			if t := strings.TrimSpace(s); t != "" {
				ids = append(ids, t)
			}
		}
		batch, err := store.PrepareApprovalBatch(ids)
		if err != nil {
			return err
		}
		if grant {
			if err := store.GrantBatchApproval(batch, true); err != nil {
				return err
			}
		}
		return emit(cf.asJSON, batch, fmt.Sprintf("approval_id=%s status=%s digest=%s jobs=%d", batch.ApprovalID, batch.Status, batch.Digest[:12], len(batch.Items)))
	})
}

func cmdPrefill(args []string) error {
	var approvalID, jobID string
	var headless bool
	return withStore("prefill", args, true, true, func(fs *flag.FlagSet) {
		fs.StringVar(&approvalID, "approval", "", "bound batch approval id")
		fs.StringVar(&jobID, "job", "", "job id")
		fs.BoolVar(&headless, "headless", false, "headless mode for local automated tests only")
	}, func(cf *commonFlags, store *workflow.Store) error {
		if store.Config.Execution.BrowserMode == "disabled" {
			return fmt.Errorf("browser_mode is disabled; use the saved packet for manual entry")
		}
		pkt, err := store.VerifyApprovalForPrefill(approvalID, jobID)
		if err != nil {
			return err
		}
		job, err := store.GetJob(jobID)
		if err != nil {
			return err
		}
		pii := &config.PII{
			FirstName: store.Config.Applicant.Identity.FirstName,
			LastName:  store.Config.Applicant.Identity.LastName,
			Email:     store.Config.Applicant.Identity.Email,
			Phone:     store.Config.Applicant.Identity.Phone,
			City:      store.Config.Applicant.Identity.Location,
			State:     store.Config.Applicant.Identity.Region,
			Country:   store.Config.Applicant.Identity.Country,
		}
		pii.Links.LinkedIn = store.Config.Applicant.Links["linkedin"]
		pii.Links.GitHub = store.Config.Applicant.Links["github"]
		pii.Links.Portfolio = store.Config.Applicant.Links["portfolio"]
		var report submitter.InteractiveFillReport
		var fillErr error
		navErr := withPage(pkt.DestinationURL, headless, func(page playwright.Page) error {
			report, fillErr = submitter.FillInteractiveApplication(submitter.InteractiveFillPlan{
				Page: page, ExpectedURL: pkt.DestinationURL, Filter: security.NewQuarantineLayer(),
				CompanyName: pkt.Company, PII: pii, ApprovedAnswers: pkt.ApprovedAnswers, ResumePath: pkt.ResumePath,
			})
			return nil
		})
		if navErr != nil {
			return navErr
		}
		_ = store.TransitionJob(jobID, job.StateVersion, report.State, strings.Join(report.Errors, "; "))
		_ = emit(cf.asJSON, report, fmt.Sprintf("state=%s filled=%d/%d unresolved_required=%d uploads=%v", report.State, report.CorrectlyFilled, report.EligibleTotal, report.UnresolvedRequired, report.VerifiedUploads))
		return fillErr
	})
}

func cmdConfirm(args []string) error {
	var jobID, outcome, note string
	return withStore("confirm", args, true, false, func(fs *flag.FlagSet) {
		fs.StringVar(&jobID, "job", "", "job id")
		fs.StringVar(&outcome, "outcome", workflow.StateConfirmed, "CONFIRMED|SUBMISSION_UNCONFIRMED|EXPIRED|NEEDS_HUMAN")
		fs.StringVar(&note, "note", "", "confirmation reference or note")
	}, func(cf *commonFlags, store *workflow.Store) error {
		if err := store.ConfirmOutcome(jobID, outcome, note); err != nil {
			return err
		}
		return emit(cf.asJSON, map[string]any{"job_id": jobID, "outcome": outcome}, fmt.Sprintf("job=%s outcome=%s", jobID, outcome))
	})
}

func cmdFunnel(cmd string, args []string) error {
	return withStore(cmd, args, false, false, nil, func(cf *commonFlags, store *workflow.Store) error {
		counts, err := store.FunnelCounts()
		if err != nil {
			return err
		}
		if cmd == "metrics" {
			qualified := counts[workflow.StateQualified] + counts[workflow.StatePrepared] + counts[workflow.StateAwaitingPrefillApproval] + counts[workflow.StateNeedsHuman] + counts[workflow.StateReadyForSubmission] + counts[workflow.StateSubmissionUnconfirmed] + counts[workflow.StateConfirmed]
			return emit(cf.asJSON, map[string]any{
				"schema": "career_agent.metrics/v1", "applicant_id": store.Config.Applicant.ID,
				"funnel_counts": counts, "qualified_total": qualified,
				"ready_for_submission": counts[workflow.StateReadyForSubmission],
				"blocked_needs_human":  counts[workflow.StateNeedsHuman],
				"unconfirmed":          counts[workflow.StateSubmissionUnconfirmed],
				"confirmed":            counts[workflow.StateConfirmed],
				"data_root_name":       filepath.Base(store.Paths.DataRoot),
			}, fmt.Sprintf("applicant=%s qualified=%d ready=%d needs_human=%d confirmed=%d funnel=%v", store.Config.Applicant.ID, qualified, counts[workflow.StateReadyForSubmission], counts[workflow.StateNeedsHuman], counts[workflow.StateConfirmed], counts))
		}
		jobs, err := store.ListJobs()
		if err != nil {
			return err
		}
		return emit(cf.asJSON, map[string]any{
			"schema": "career_agent.status/v1", "applicant_id": store.Config.Applicant.ID,
			"campaign": store.Config.ActiveCampaign, "confirmed": store.Config.Applicant.Confirmed,
			"counts": counts, "jobs": jobs,
		}, fmt.Sprintf("applicant=%s campaign=%s total=%d counts=%v", store.Config.Applicant.ID, store.Config.ActiveCampaign, len(jobs), counts))
	})
}

func cmdReconcile(args []string) error {
	return withStore("reconcile-evidence", args, false, false, nil, func(cf *commonFlags, store *workflow.Store) error {
		snap, err := loadFirstSnapshot(store.Config)
		if err != nil {
			return err
		}
		if snap == nil {
			return fmt.Errorf("no evidence_sources configured for applicant %q", store.Config.Applicant.ID)
		}
		diff := evidence.ReconcilePrivateFacts(store.Config, snap)
		return emit(cf.asJSON, diff, fmt.Sprintf("source=%s rev=%s has_conflicts=%v entries=%d", diff.SourceID, diff.SourceRevision, diff.HasConflicts, len(diff.Entries)))
	})
}
