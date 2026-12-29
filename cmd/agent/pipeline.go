package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/howlcipher/Career_Agent_Core/pkg/config"
	"github.com/howlcipher/Career_Agent_Core/pkg/graph"
	"github.com/howlcipher/Career_Agent_Core/pkg/mcp"
	"github.com/howlcipher/Career_Agent_Core/pkg/parser"
	"github.com/howlcipher/Career_Agent_Core/pkg/scraper"
	"github.com/howlcipher/Career_Agent_Core/pkg/security"
	"github.com/howlcipher/Career_Agent_Core/pkg/storage"
	"github.com/howlcipher/Career_Agent_Core/pkg/submitter"
)

func checkJobAliveGuarded(ctx context.Context, jobURL string, guard *security.NetworkGuard) error {
	var client *http.Client
	if guard != nil {
		client = guard.HTTPClient(10 * time.Second)
	}
	return checkJobAliveWithClient(ctx, jobURL, client)
}

const (
	StateInit       graph.State = "INIT"
	StateDiscovery  graph.State = "DISCOVERY"
	StateScoring    graph.State = "SCORING"
	StateTailoring  graph.State = "TAILORING"
	StateSubmission graph.State = "SUBMISSION"
	StateEnd        graph.State = "END"
)

type JobState struct {
	Job                scraper.Job
	WorkerID           int
	RawJobHTML         string
	TailoredContext    string
	ProfileConstraints map[string]interface{}
	ScrapedData        map[string]string
	Score              int
	DocsDir            string
	ToneVariantLabel   string
	HasToneVariant     bool
}

// genErrorClass is how a pipeline generation call should react to a
// provider error: retry with backoff, or abandon the whole batch.
type genErrorClass int

const (
	genErrorTerminal genErrorClass = iota
	genErrorRetryable
	genErrorFatalQuota
)

// classifyGenerationError distinguishes a genuine hard quota from an
// ordinary transient condition. Only "Quota exceeded" -- Gemini's own
// wording for an exhausted daily allotment -- is fatal. A bare "429" is not:
// on Anthropic it is the routine per-minute rate limit the retry loop is
// built to back off from, and even Gemini's SDK returns 429 for both the
// per-minute and per-day cases, so the status code alone cannot tell them
// apart (bugs.md #444).
func classifyGenerationError(err error) genErrorClass {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "Quota exceeded"):
		return genErrorFatalQuota
	case strings.Contains(msg, "429"),
		strings.Contains(msg, "connect:"),
		strings.Contains(msg, "no route to host"),
		strings.Contains(msg, "deadline exceeded"):
		return genErrorRetryable
	default:
		return genErrorTerminal
	}
}

// classifyAttemptOutcome preserves the existing coarse terminal class for
// compatibility while retaining a normalized reason code for the stage
// ledger. Codes are fixed operational labels, never raw page or error text.
func classifyAttemptOutcome(err error) (storage.TerminalClass, string) {
	if err == nil {
		return storage.AttemptApplied, "confirmed_submission"
	}
	if errors.Is(err, security.ErrPromptInjectionDetected) {
		return storage.AttemptOtherFailure, "prompt_injection_quarantine"
	}
	if errors.Is(err, submitter.ErrAwaitingHumanReview) || errors.Is(err, submitter.ErrSubmitClickDisabled) {
		return storage.AttemptAwaitingReview, "awaiting_human_review"
	}
	if errors.Is(err, submitter.ErrCaptchaBlocked) {
		return storage.AttemptPostSubmitCaptcha, "post_submit_captcha"
	}
	if errors.Is(err, submitter.ErrAuthWall) || errors.Is(err, submitter.ErrNeedsUnprovidedAttestation) || submitter.IsManualReviewError(err) {
		return storage.AttemptManualAccountGate, "manual_account_gate"
	}
	if errors.Is(err, submitter.ErrUncommittableField) {
		return storage.AttemptValidationFailure, "uncommittable_field"
	}
	if strings.Contains(strings.ToLower(err.Error()), "target closed") {
		return storage.AttemptOtherFailure, "browser_crash_recovery_exhausted"
	}
	return storage.AttemptOtherFailure, "generic_fill_failure"
}

type JobPipelineDeps struct {
	NetworkGuard   *security.NetworkGuard
	Profile        *config.Profile
	PIIData        *config.PII
	Client         *mcp.Client
	Filter         *security.QuarantineLayer
	Submitter      *submitter.Pipeline
	RAGEnabled     bool
	Cancel         context.CancelFunc
	CircuitBreaker *domainCircuitBreaker
}

func buildJobPipeline(deps JobPipelineDeps) *graph.Graph[*JobState] {
	g := graph.NewGraph[*JobState]()

	g.AddNode(StateInit, func(ctx context.Context, state *JobState) (graph.State, error) {
		job := state.Job
		workerID := state.WorkerID
		if scraper.IsKnownJunkJobURL(job.URL) {
			log.Printf("[Worker-%d] Skipping known-junk URL (never a posting): %s", workerID, job.URL)
			if err := storage.UpdateFunnelStatusInvalid(job.URL, storage.InvalidURLReasonMalformed); err != nil {
				log.Printf("[Worker-%d] Failed to mark known-junk URL invalid: %v", workerID, err)
			}
			return StateEnd, nil
		}
		if err := deps.NetworkGuard.ValidateURL(ctx, job.URL); err != nil {
			if errors.Is(err, security.ErrUnsafeNetworkTarget) {
				log.Printf("[Worker-%d] Unsafe job URL blocked.", workerID)
				if statusErr := storage.UpdateFunnelStatusInvalid(job.URL, storage.InvalidURLReasonMalformed); statusErr != nil {
					log.Printf("[Worker-%d] Failed to mark unsafe URL invalid: %v", workerID, statusErr)
				}
			} else if isPermanentDNSNotFound(err) {
				log.Printf("[Worker-%d] Job URL has no DNS record; terminalizing without retry: %v", workerID, err)
				if statusErr := storage.UpdateFunnelStatusWithReason(job.URL, "RETRY_EXHAUSTED", "dns_not_found"); statusErr != nil {
					log.Printf("[Worker-%d] Failed to record permanent DNS failure: %v", workerID, statusErr)
				}
			} else {
				log.Printf("[Worker-%d] Job URL could not be resolved safely; leaving it retryable: %v", workerID, err)
				if statusErr := storage.UpdateFunnelStatusRetryable(job.URL, err.Error()); statusErr != nil {
					log.Printf("[Worker-%d] Failed to return job to the discovery queue: %v", workerID, statusErr)
				}
			}
			return StateEnd, nil
		}
		if deps.Profile != nil && deps.Profile.DuplicateCooldownDays > 0 {
			if err := storage.UpdateFunnelIdentity(job.URL, job.Location, job.Remote); err != nil {
				log.Printf("[Worker-%d] Failed to save duplicate-check identity for %s: %v", workerID, job.CompanyName, err)
			} else {
				cooldown := time.Duration(deps.Profile.DuplicateCooldownDays) * 24 * time.Hour
				duplicate, err := storage.DuplicateApplicationExists(job.CompanyName, job.Title, job.Location, job.Remote, cooldown)
				if err != nil {
					log.Printf("[Worker-%d] Failed to check duplicate cooldown for %s: %v", workerID, job.CompanyName, err)
				} else if duplicate {
					log.Printf("[Worker-%d] Skipping %s: an equivalent application is within the %d-day cooldown.", workerID, job.CompanyName, deps.Profile.DuplicateCooldownDays)
					if err := storage.UpdateFunnelStatusWithReason(job.URL, "SKIPPED", storage.SkippedReasonDuplicateCooldown); err != nil {
						log.Printf("[Worker-%d] Failed to record duplicate cooldown skip for %s: %v", workerID, job.CompanyName, err)
					}
					return StateEnd, nil
				}
			}
		}
		if err := storage.UpdateFunnelStatus(job.URL, "PROCESSING"); err != nil {
			log.Printf("[Worker-%d] Failed to claim %s for processing: %v", workerID, job.CompanyName, err)
			return StateEnd, nil
		}

		preflightDomain := getATSProvider(job.URL)
		if deps.CircuitBreaker != nil && !deps.CircuitBreaker.allow(preflightDomain) {
			log.Printf("[Worker-%d] Circuit open for %s; skipping pre-flight check and returning job to the queue.", workerID, preflightDomain)
			if statusErr := storage.DeferFunnelStatus(job.URL, circuitBreakerCooldown); statusErr != nil {
				log.Printf("[Worker-%d] Failed to return job to the discovery queue: %v", workerID, statusErr)
			}
			return StateEnd, nil
		}
		checkErr := checkJobAliveGuarded(ctx, job.URL, deps.NetworkGuard)
		if deps.CircuitBreaker != nil {
			if checkErr == nil || errors.Is(checkErr, errDeadRedirect) {
				deps.CircuitBreaker.recordSuccess(preflightDomain)
			} else {
				deps.CircuitBreaker.recordFailure(preflightDomain)
			}
		}
		if checkErr != nil {
			if errors.Is(checkErr, errDeadRedirect) {
				log.Printf("[Worker-%d] Pre-flight check failed: Job posting is no longer available for %s: %v", workerID, job.CompanyName, checkErr)
				if statusErr := storage.UpdateFunnelStatusInvalid(job.URL, storage.InvalidURLReasonExpired); statusErr != nil {
					log.Printf("[Worker-%d] Failed to mark dead job invalid: %v", workerID, statusErr)
				}
			} else {
				log.Printf("[Worker-%d] Pre-flight check retryable error for %s: %v", workerID, job.CompanyName, checkErr)
				if statusErr := storage.UpdateFunnelStatusRetryable(job.URL, checkErr.Error()); statusErr != nil {
					log.Printf("[Worker-%d] Failed to return job to the discovery queue: %v", workerID, statusErr)
				}
			}
			return StateEnd, nil
		}

		nameLower := strings.ToLower(job.CompanyName)
		for _, ex := range deps.Profile.ExcludeCompanies {
			if strings.Contains(nameLower, strings.ToLower(ex)) {
				log.Printf("[Worker-%d] Security Block: Skipping %s (Found in ExcludeCompanies blocklist)", workerID, job.CompanyName)
				if err := storage.UpdateFunnelStatus(job.URL, "SKIPPED"); err != nil {
					log.Printf("[Worker-%d] Failed to record blocklist skip for %s: %v", workerID, job.CompanyName, err)
				}
				return StateEnd, nil
			}
		}

		return StateDiscovery, nil
	})

	g.AddNode(StateDiscovery, func(ctx context.Context, state *JobState) (graph.State, error) {
		job := state.Job
		workerID := state.WorkerID

		if job.Description == "" {
			fetchDomain := getATSProvider(job.URL)
			if deps.CircuitBreaker != nil && !deps.CircuitBreaker.allow(fetchDomain) {
				log.Printf("[Worker-%d] Circuit open for %s; skipping job page fetch and returning job to the queue.", workerID, fetchDomain)
				if statusErr := storage.DeferFunnelStatus(job.URL, circuitBreakerCooldown); statusErr != nil {
					log.Printf("[Worker-%d] Failed to return job to the discovery queue: %v", workerID, statusErr)
				}
				return StateEnd, nil
			}

			log.Printf("[Worker-%d] Fetching job description for %s...", workerID, job.CompanyName)
			httpClient := deps.NetworkGuard.HTTPClient(10 * time.Second)
			fetchResult, fetchErr := fetchJobPage(ctx, httpClient, job.URL, nil)

			if deps.CircuitBreaker != nil {
				// fetchResult.statusCode is only ever set once a response
				// actually came back from the server (main.go sets it
				// immediately after a successful client.Do, before branching
				// on the status code) -- so its presence, not fetchErr or
				// disposition, is what actually distinguishes "the domain is
				// reachable" (200, 404/410, weak content, even a stray
				// 401/403) from "the retry loop exhausted on a genuine
				// transport-level failure" (statusCode never set).
				if fetchErr == nil || fetchResult.statusCode != 0 {
					deps.CircuitBreaker.recordSuccess(fetchDomain)
				} else {
					deps.CircuitBreaker.recordFailure(fetchDomain)
				}
			}

			if errors.Is(fetchErr, errJobPageWeakContent) && isRawJobPageCaptchaBlocked(job.URL, fetchResult.html, fetchResult.description) {
				log.Printf("[Worker-%d] Security/Captcha block detected for %s. Skipping job to save API tokens.", workerID, job.CompanyName)
				if statusErr := storage.UpdateFunnelStatus(job.URL, "BLOCKED_CAPTCHA"); statusErr != nil {
					log.Printf("[Worker-%d] Failed to record CAPTCHA block for %s: %v", workerID, job.CompanyName, statusErr)
				}
				return StateEnd, nil
			}
			if fetchErr != nil {
				switch fetchResult.disposition {
				case jobPageTerminal:
					log.Printf("[Worker-%d] Job posting is no longer available for %s: %v", workerID, job.CompanyName, fetchErr)
					if statusErr := storage.UpdateFunnelStatusInvalid(job.URL, storage.InvalidURLReasonExpired); statusErr != nil {
						log.Printf("[Worker-%d] Failed to mark unavailable job invalid: %v", workerID, statusErr)
					}
				default:
					log.Printf("[Worker-%d] Job page fetch is retryable for %s: %v", workerID, job.CompanyName, fetchErr)
					if statusErr := storage.UpdateFunnelStatusRetryable(job.URL, fetchErr.Error()); statusErr != nil {
						log.Printf("[Worker-%d] Failed to return job to the discovery queue: %v", workerID, statusErr)
					}
				}
				return StateEnd, nil
			}

			if isRawJobPageCaptchaBlocked(job.URL, fetchResult.html, fetchResult.description) {
				log.Printf("[Worker-%d] Security/Captcha block detected for %s. Skipping job to save API tokens.", workerID, job.CompanyName)
				if statusErr := storage.UpdateFunnelStatus(job.URL, "BLOCKED_CAPTCHA"); statusErr != nil {
					log.Printf("[Worker-%d] Failed to record CAPTCHA block for %s: %v", workerID, job.CompanyName, statusErr)
				}
				return StateEnd, nil
			}

			state.RawJobHTML = fetchResult.html
			state.Job.Description = fetchResult.description
		}

		if storage.HasApplied(job.URL) {
			log.Printf("[Worker-%d] Duplicate check: Already applied to %s. Skipping.", workerID, job.CompanyName)
			storage.UpdateFunnelStatus(job.URL, "APPLIED")
			return StateEnd, nil
		}

		// Hard eligibility gate, applied before scoring so a high fit score,
		// an attractive title, or a job that was already sitting in the
		// queue before this rule existed can never override it. This is the
		// authoritative check: it runs once the full description has been
		// fetched, unlike the cheaper location-only checks upstream in
		// discovery, and every path that can reach scoring, the
		// assisted-apply queue, or auto-submit goes through this same node.
		if deps.Profile != nil {
			eligible, reason := config.IsEligibleJob(config.JobEligibilityInput{
				Title:         job.Title,
				Location:      job.Location,
				Description:   job.Description,
				RemoteClaimed: job.Remote,
			}, deps.Profile)
			if !eligible {
				log.Printf("[Worker-%d] Ineligible: %s (%s) rejected: %s", workerID, job.CompanyName, job.Title, reason)
				if err := storage.UpdateFunnelStatusWithReason(job.URL, "SKIPPED", "ineligible_"+reason); err != nil {
					log.Printf("[Worker-%d] Failed to record ineligibility for %s: %v", workerID, job.CompanyName, err)
				}
				return StateEnd, nil
			}
		}

		state.ScrapedData = map[string]string{
			"title": state.Job.Title,
			"desc":  state.Job.Description,
		}

		return StateScoring, nil
	})

	g.AddNode(StateScoring, func(ctx context.Context, state *JobState) (graph.State, error) {
		job := state.Job
		workerID := state.WorkerID

		skipJob := false
		stopWorker := false
		quarantineErr := runQuarantinedPostingModelStage(
			postingPayload{
				url:         job.URL,
				companyName: job.CompanyName,
				title:       job.Title,
				description: job.Description,
				rawHTML:     state.RawJobHTML,
			},
			postingQuarantineDependencies{
				filter:        deps.Filter,
				logDetections: storage.LogPromptInjectionDetections,
				updateStatus:  storage.UpdateFunnelStatus,
			},
			func() {
				if deps.RAGEnabled {
					jobDescText := job.Title + "\n" + job.Description
					var jobEmb []float32
					var embErr error
					for attempt := 1; attempt <= 3; attempt++ {
						jobEmb, embErr = deps.Client.GetEmbedding(jobDescText)
						if embErr == nil {
							break
						}
						if classifyGenerationError(embErr) == genErrorRetryable {
							log.Printf("[Worker-%d] Network or Rate Limit error getting embedding (attempt %d/3). Sleeping with backoff...", workerID, attempt)
							time.Sleep(mcp.ExponentialBackoff(attempt))
						} else {
							break
						}
					}

					if embErr == nil {
						topChunks, retrieveErr := parser.RetrieveTopK(jobEmb, 5)
						if retrieveErr != nil {
							log.Printf("[Worker-%d] Failed to retrieve grounded career context: %v", workerID, retrieveErr)
							if statusErr := storage.UpdateFunnelStatusRetryable(job.URL, retrieveErr.Error()); statusErr != nil {
								log.Printf("[Worker-%d] Failed to return job after RAG retrieval error: %v", workerID, statusErr)
							}
							skipJob = true
							return
						}
						var sb strings.Builder
						sb.WriteString("Highly Relevant Career Context (Retrieved via RAG):\n\n")
						for _, tc := range topChunks {
							sb.WriteString(tc.Text + "\n\n")
						}
						state.TailoredContext = sb.String()
					} else {
						log.Printf("[RAG] Embedding failed after retries: %v", embErr)
						if statusErr := storage.UpdateFunnelStatusRetryable(job.URL, embErr.Error()); statusErr != nil {
							log.Printf("[Worker-%d] Failed to return job after RAG embedding error: %v", workerID, statusErr)
						}
						skipJob = true
						return
					}
				}

				if err := deps.Filter.CheckPayload(state.TailoredContext); err != nil {
					log.Printf("[Worker-%d] Security quarantine triggered on trusted RAG output: %v", workerID, err)
					if statusErr := storage.UpdateFunnelStatus(job.URL, "QUARANTINED_RAG_CONTEXT"); statusErr != nil {
						log.Printf("[Worker-%d] Failed to record trusted RAG quarantine for %s: %v", workerID, job.CompanyName, statusErr)
					}
					skipJob = true
					return
				}

				var selectedTone string
				state.ToneVariantLabel, selectedTone, state.HasToneVariant = config.SelectToneVariant(deps.Profile.CoverLetterTones)
				coverLetterTone := deps.Profile.CoverLetterTone
				if state.HasToneVariant {
					coverLetterTone = selectedTone
				}

				state.ProfileConstraints = map[string]interface{}{
					"salary_floor":        deps.Profile.SalaryFloor,
					"target_compensation": deps.Profile.TargetComp,
					"remote_only":         deps.Profile.RemoteOnly,
					"cover_letter_tone":   coverLetterTone,
					"location":            deps.PIIData.Address,
				}

				var scoreErr error
				if deps.Profile.SkipScoring {
					log.Printf("[Worker-%d] SkipScoring enabled: bypassed LLM fit evaluation for %s", workerID, job.CompanyName)
					state.Score = 100
				} else {
				scoreRetryLoop:
					for attempt := 1; attempt <= 3; attempt++ {
						state.Score, scoreErr = deps.Client.ScoreJob(state.ScrapedData, state.ProfileConstraints, state.TailoredContext)
						if scoreErr == nil {
							break
						}
						switch classifyGenerationError(scoreErr) {
						case genErrorFatalQuota:
							log.Printf("[Worker-%d] CRITICAL: %s API daily quota exceeded scoring job %s. Shutting down agent...", workerID, deps.Client.ProviderName(), job.CompanyName)
							deps.Cancel()
							stopWorker = true
							return
						case genErrorRetryable:
							log.Printf("[Worker-%d] Rate limit or network error scoring job %s (attempt %d/3). Sleeping with backoff...", workerID, job.CompanyName, attempt)
							time.Sleep(mcp.ExponentialBackoff(attempt))
						default:
							break scoreRetryLoop
						}
					}
				}

				if scoreErr != nil {
					log.Printf("[Worker-%d] Failed to score job for %s after retries: %v", workerID, job.CompanyName, scoreErr)
					if statusErr := storage.UpdateFunnelStatus(job.URL, "FAILED_SCORE"); statusErr != nil {
						log.Printf("[Worker-%d] Failed to record score failure for %s: %v", workerID, job.CompanyName, statusErr)
					}
					time.Sleep(1 * time.Second)
					skipJob = true
				}
			},
		)

		if quarantineErr != nil {
			log.Printf("[Worker-%d] Posting quarantined before model use for %s: %v", workerID, job.CompanyName, quarantineErr)
			return StateEnd, nil
		}
		if stopWorker {
			return StateEnd, nil // Cancellation handles stopping
		}
		if skipJob {
			return StateEnd, nil
		}

		minFitScore := deps.Profile.MinimumFitScore
		if state.Score < minFitScore {
			log.Printf("[Worker-%d] Fit Score Pipeline: %s scored %d. Skipping because it is under %d.", workerID, job.CompanyName, state.Score, minFitScore)
			if err := storage.UpdateFunnelStatusWithReasonAndScore(job.URL, "SKIPPED", "below_minimum_fit_score", state.Score); err != nil {
				log.Printf("[Worker-%d] Failed to record fit score for %s: %v", workerID, job.CompanyName, err)
			}
			time.Sleep(1 * time.Second)
			return StateEnd, nil
		}

		log.Printf("[Worker-%d] Fit Score Pipeline: %s scored %d! Proceeding with application.", workerID, job.CompanyName, state.Score)
		if err := storage.UpdateFunnelStatusWithScore(job.URL, "PROCESSING", state.Score); err != nil {
			log.Printf("[Worker-%d] Failed to record fit score for %s: %v", workerID, job.CompanyName, err)
		}

		if deps.Profile.AutoSubmit || job.Intent == "promoted" {
			return StateTailoring, nil
		}
		storage.UpdateFunnelStatusWithReason(job.URL, "PROCESSED_MANUAL", "find_only_threshold_met")
		return StateEnd, nil
	})

	g.AddNode(StateTailoring, func(ctx context.Context, state *JobState) (graph.State, error) {
		job := state.Job
		workerID := state.WorkerID

		freshnessDomain := getATSProvider(job.URL)
		if deps.CircuitBreaker != nil && !deps.CircuitBreaker.allow(freshnessDomain) {
			log.Printf("[Worker-%d] Circuit open for %s; skipping post-score freshness check and returning job to the queue.", workerID, freshnessDomain)
			if statusErr := storage.DeferFunnelStatus(job.URL, circuitBreakerCooldown); statusErr != nil {
				log.Printf("[Worker-%d] Failed to return job to the discovery queue: %v", workerID, statusErr)
			}
			return StateEnd, nil
		}

		log.Printf("[Worker-%d] Revalidating posting freshness for %s before document generation...", workerID, job.CompanyName)
		freshnessStart := time.Now()
		checkErr := checkJobAliveGuarded(ctx, job.URL, deps.NetworkGuard)
		if deps.CircuitBreaker != nil {
			if checkErr == nil || errors.Is(checkErr, errDeadRedirect) {
				deps.CircuitBreaker.recordSuccess(freshnessDomain)
			} else {
				deps.CircuitBreaker.recordFailure(freshnessDomain)
			}
		}
		if checkErr != nil {
			log.Printf("[Worker-%d] Post-score freshness check took %s", workerID, time.Since(freshnessStart))
			if errors.Is(checkErr, errDeadRedirect) {
				log.Printf("[Worker-%d] Post-score check failed: Job posting expired during scoring for %s: %v", workerID, job.CompanyName, checkErr)
				if statusErr := storage.UpdateFunnelStatusInvalid(job.URL, storage.InvalidURLReasonExpired); statusErr != nil {
					log.Printf("[Worker-%d] Failed to mark dead job invalid: %v", workerID, statusErr)
				}
				_ = storage.RecordAttempt(storage.ApplicationAttempt{
					Source:        getATSProvider(job.URL),
					URL:           job.URL,
					TerminalClass: storage.AttemptDeadPosting,
					StartedAt:     freshnessStart,
					EndedAt:       time.Now(),
					InferenceMs:   int(time.Since(freshnessStart).Milliseconds()),
				})
			} else {
				log.Printf("[Worker-%d] Post-score check retryable error for %s: %v", workerID, job.CompanyName, checkErr)
				if statusErr := storage.UpdateFunnelStatusRetryable(job.URL, checkErr.Error()); statusErr != nil {
					log.Printf("[Worker-%d] Failed to return job to the discovery queue: %v", workerID, statusErr)
				}
			}
			return StateEnd, nil
		}
		log.Printf("[Worker-%d] Post-score freshness check passed for %s in %s", workerID, job.CompanyName, time.Since(freshnessStart))

		if err := deps.Submitter.SaveCheckpoint(job.CompanyName, job.URL, "INITIATED"); err != nil {
			log.Printf("[Worker-%d] Failed to checkpoint: %v", workerID, err)
		}

		return StateSubmission, nil
	})

	g.AddNode(StateSubmission, func(ctx context.Context, state *JobState) (graph.State, error) {
		job := state.Job
		workerID := state.WorkerID

		generateDocsFunc := func() (string, string, error) {
			if deps.Profile.UseMasterCoverLetter {
				coverPath := deps.Profile.ResolvedMasterCoverLetterPath()
				letterText := "Cover letters are disabled (send_cover_letter: false); none was sent with this application."
				if coverPath != "" {
					text, readErr := parser.ExtractDocumentText(coverPath)
					if readErr != nil {
						log.Printf("[Worker-%d] Failed to read master cover letter %s: %v", workerID, coverPath, readErr)
						return "", "", fmt.Errorf("failed to read master cover letter: %w", readErr)
					}
					letterText = text
				}
				const untailoredNote = "Master documents used for this application (use_master_cover_letter is enabled); no per-job tailoring was generated."
				var saveErr error
				state.DocsDir, saveErr = storage.SaveApplication(job.CompanyName, job.Title, job.Location, job.URL, untailoredNote, letterText, untailoredNote)
				if saveErr != nil {
					log.Printf("[Worker-%d] Failed to save application for %s: %v", workerID, job.CompanyName, saveErr)
					return "", "", saveErr
				}
				if coverPath == "" {
					log.Printf("[Worker-%d] Using master resume for %s (no per-job tailoring, cover letter disabled)", workerID, job.CompanyName)
				} else {
					log.Printf("[Worker-%d] Using master resume and master cover letter (%s) for %s (no per-job tailoring)", workerID, coverPath, job.CompanyName)
				}
				return masterResumePath, coverPath, nil
			}

			var resume, coverLetter, interviewPrep string
			var processErr error
		processRetryLoop:
			for attempt := 1; attempt <= 3; attempt++ {
				resume, coverLetter, interviewPrep, processErr = deps.Client.ProcessJobApplication(state.ScrapedData, state.ProfileConstraints, state.TailoredContext)
				if processErr == nil {
					break
				}
				switch classifyGenerationError(processErr) {
				case genErrorFatalQuota:
					log.Printf("[Worker-%d] CRITICAL: %s API daily quota exceeded processing job %s. Shutting down agent...", workerID, deps.Client.ProviderName(), job.CompanyName)
					deps.Cancel()
					return "", "", fmt.Errorf("quota exceeded")
				case genErrorRetryable:
					log.Printf("[Worker-%d] Rate limit or network error processing application %s (attempt %d/3). Sleeping with backoff...", workerID, job.CompanyName, attempt)
					time.Sleep(mcp.ExponentialBackoff(attempt))
				default:
					break processRetryLoop
				}
			}

			if processErr != nil {
				log.Printf("[Worker-%d] Failed to process job for %s after retries: %v", workerID, job.CompanyName, processErr)
				return "", "", processErr
			}

			state.DocsDir, processErr = storage.SaveApplication(job.CompanyName, job.Title, job.Location, job.URL, resume, coverLetter, interviewPrep)
			if processErr != nil {
				log.Printf("[Worker-%d] Failed to save application for %s: %v", workerID, job.CompanyName, processErr)
				return "", "", processErr
			}
			if state.HasToneVariant {
				if err := storage.UpdateToneVariant(job.URL, state.ToneVariantLabel); err != nil {
					log.Printf("[Worker-%d] Failed to record tone variant for %s: %v", workerID, job.CompanyName, err)
				}
			}

			log.Printf("[Worker-%d] Successfully generated and saved application for %s", workerID, job.CompanyName)

			if !deps.Profile.ShouldSendCoverLetter() {
				return masterResumePath, "", nil
			}
			return masterResumePath, storage.CoverLetterPath(job.CompanyName, job.URL), nil
		}

		attemptStart := time.Now()
		err := submitter.AttemptSubmit(deps.Submitter.Browser, deps.Filter, deps.Client, deps.Client, job.CompanyName, job.URL, generateDocsFunc, deps.PIIData, state.TailoredContext, deps.Profile.HeadlessBrowser, deps.Profile.CopilotMode, deps.Profile.AutoSubmitClick)
		inferenceMs := int(time.Since(attemptStart).Milliseconds())

		terminalClass, reasonCode := classifyAttemptOutcome(err)

		_ = storage.RecordAttempt(storage.ApplicationAttempt{
			Source:        getATSProvider(job.URL),
			URL:           job.URL,
			TerminalClass: terminalClass,
			ReasonCode:    reasonCode,
			StartedAt:     attemptStart,
			EndedAt:       time.Now(),
			InferenceMs:   inferenceMs,
		})

		if errors.Is(err, security.ErrPromptInjectionDetected) {
			log.Printf("[Worker-%d] %s's browser DOM was quarantined before model use: %v", workerID, job.CompanyName, err)
			if checkpointErr := deps.Submitter.SaveCheckpoint(job.CompanyName, job.URL, promptInjectionQuarantineStatus); checkpointErr != nil {
				log.Printf("[Worker-%d] Failed to checkpoint browser quarantine for %s: %v", workerID, job.CompanyName, checkpointErr)
			}
			if statusErr := storage.UpdateFunnelStatusWithReason(job.URL, promptInjectionQuarantineStatus, reasonCode); statusErr != nil {
				log.Printf("[Worker-%d] Failed to record browser quarantine for %s: %v", workerID, job.CompanyName, statusErr)
			}
		} else if errors.Is(err, submitter.ErrAwaitingHumanReview) || errors.Is(err, submitter.ErrSubmitClickDisabled) {
			log.Printf("[Worker-%d] %s form filled — awaiting human review: %v", workerID, job.CompanyName, err)
			deps.Submitter.SaveCheckpoint(job.CompanyName, job.URL, "AWAITING_REVIEW")
			storage.UpdateFunnelStatus(job.URL, "AWAITING_REVIEW")
			if planErr := storage.EnsureAssistedPlanForURL(job.URL, "AWAITING_REVIEW"); planErr != nil {
				log.Printf("[Worker-%d] Failed to create assisted plan: %v", workerID, planErr)
			}
			state.DocsDir, _ = storage.MoveToManualApply(state.DocsDir)
			_ = storage.LogCopilotReview(job.CompanyName, job.Title, job.URL, state.DocsDir)
		} else if errors.Is(err, submitter.ErrAuthWall) || errors.Is(err, submitter.ErrNeedsUnprovidedAttestation) || errors.Is(err, submitter.ErrFormTooLargeForModel) || submitter.IsManualReviewError(err) {
			log.Printf("[Worker-%d] %s queued for manual submission: %v", workerID, job.CompanyName, err)
			deps.Submitter.SaveCheckpoint(job.CompanyName, job.URL, "MANUAL_REQUIRED")
			storage.UpdateFunnelStatus(job.URL, "MANUAL_REQUIRED")
			if planErr := storage.EnsureAssistedPlanForURL(job.URL, "MANUAL_REQUIRED"); planErr != nil {
				log.Printf("[Worker-%d] Failed to create assisted plan: %v", workerID, planErr)
			}
			state.DocsDir, _ = storage.MoveToManualApply(state.DocsDir)
			_ = storage.LogManualRequired(job.CompanyName, job.Title, job.URL, state.DocsDir)
		} else if errors.Is(err, submitter.ErrCaptchaBlocked) {
			log.Printf("[Worker-%d] %s is behind a bot-protection challenge — marked BLOCKED_CAPTCHA: %v", workerID, job.CompanyName, err)
			deps.Submitter.SaveCheckpoint(job.CompanyName, job.URL, "BLOCKED_CAPTCHA")
			storage.UpdateFunnelStatus(job.URL, "BLOCKED_CAPTCHA")
			if planErr := storage.EnsureAssistedPlanForURL(job.URL, "BLOCKED_CAPTCHA"); planErr != nil {
				log.Printf("[Worker-%d] Failed to create assisted plan: %v", workerID, planErr)
			}
		} else if err != nil {
			log.Printf("[Worker-%d] Auto-Submit failed for %s: %v", workerID, job.CompanyName, err)
			deps.Submitter.SaveCheckpoint(job.CompanyName, job.URL, "FAILED")
			storage.UpdateFunnelStatusWithReason(job.URL, "FAILED_SUBMIT", reasonCode)
			_ = storage.LogFailedSubmission(job.CompanyName, job.Title, job.URL)
		} else {
			deps.Submitter.SaveCheckpoint(job.CompanyName, job.URL, "COMPLETED")
			storage.UpdateFunnelStatus(job.URL, "APPLIED")
			if err := storage.RecordApplicationInDB(job.CompanyName, job.Title, job.URL); err != nil {
				log.Printf("[Worker-%d] Submitted %s but failed to record the dedup row: %v", workerID, job.CompanyName, err)
			}
		}

		return StateEnd, nil
	})

	return g
}

// isPermanentDNSNotFound distinguishes an authoritative DNS name-not-found
// response from timeouts and other resolver failures. The former cannot be
// improved by retrying the same URL, while the latter remain retryable.
func isPermanentDNSNotFound(err error) bool {
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr) && dnsErr.IsNotFound
}
