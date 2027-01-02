package main

import (
	"errors"
	"fmt"
	"os"
	"time"

	"recalldock.local/recalldock/internal/store"
)

// candidateLookupError keeps an unknown candidate id actionable instead of
// surfacing the driver's "no rows" text.
func candidateLookupError(err error, id string) error {
	if errors.Is(err, store.ErrCandidateNotFound) {
		return fmt.Errorf("candidate %q not found; list pending candidates with: recalldock candidates list --all", id)
	}
	return err
}

// Local operator CLI, deliberately not exposed as an MCP/HTTP approval route.
// Host integrations must still restrict which operator capabilities an agent has.
func cmdCandidates(cfg store.Config) {
	if len(os.Args) >= 3 && os.Args[2] == "policy" {
		options, err := parseCLIOptions(os.Args[3:], []string{"--mode"}, []string{"--all"})
		if err != nil {
			fatal(err)
			return
		}
		mode := options.Values["--mode"]
		if !options.Flags["--all"] || (mode != "manual" && mode != "duplicates" && mode != "checked" && mode != "tiered") {
			fatal(errors.New("use candidates policy --all --mode manual|duplicates|checked|tiered; policy applies store-wide"))
			return
		}
		s, err := storeNew(cfg)
		if err != nil {
			fatal(err)
			return
		}
		defer s.Close()
		if err = s.SetCandidateAdmissionMode(mode); err != nil {
			fatal(err)
			return
		}
		fmt.Println("Candidate admission policy:", mode)
		return
	}
	if len(os.Args) < 3 {
		fatal(errors.New("candidates requires list, pending, show, approve, reject, revive, sweep or policy"))
		return
	}
	sub := os.Args[2]
	valueFlags := []string{"--project", "--expected", "--reason", "--limit", "--status", "--category"}
	optionArgs, positionals, err := splitCLIPositionals(os.Args[3:], valueFlags)
	if err != nil {
		fatal(err)
		return
	}
	options, err := parseCLIOptions(optionArgs, valueFlags, []string{"--json", "--all"})
	if err != nil {
		fatal(err)
		return
	}
	if len(positionals) > 1 {
		fatal(errors.New("action accepts at most one candidate ID"))
		return
	}
	id := ""
	if len(positionals) == 1 {
		id = positionals[0]
	}
	project, expected := options.Values["--project"], options.Values["--expected"]
	reason, status := options.Values["--reason"], options.Values["--status"]
	category := options.Values["--category"]
	all := options.Flags["--all"]
	defaultLimit, maxLimit := 5, 20
	if sub == "pending" {
		defaultLimit, maxLimit = 50, 200
	}
	limit, err := options.integer("--limit", defaultLimit, 1, maxLimit)
	if err != nil {
		fatal(err)
		return
	}
	if category != "" && sub != "pending" {
		fatal(errors.New("--category is only supported for candidates pending"))
		return
	}
	switch {
	case sub == "list":
		if (project == "" && !all) || (project != "" && all) || id != "" || expected != "" || reason != "" {
			fatal(errors.New("list requires --project PROJECT or --all (not both), and no candidate ID"))
			return
		}
		if status != "" && status != "review" && status != "expired" && status != "promoted" && status != "rejected" && status != "all" {
			fatal(errors.New("--status must be review, expired, promoted, rejected or all"))
			return
		}
	case sub == "pending":
		if (project == "" && !all) || (project != "" && all) || id != "" || expected != "" || reason != "" || status != "" {
			fatal(errors.New("pending requires --project PROJECT or --all (not both), and no candidate ID or review decision flags"))
			return
		}
		if category != "" && !store.IsKnownCandidateCategory(category) {
			fatal(fmt.Errorf("unknown candidate category %q", category))
			return
		}
	case sub == "sweep":
		if id != "" || project != "" || !all || expected != "" || reason != "" {
			fatal(errors.New("sweep requires --all; it applies the configured policy store-wide"))
			return
		}
	case sub == "show" || sub == "approve" || sub == "reject" || sub == "revive":
		if id == "" || project != "" || all {
			fatal(errors.New("action requires exact candidate ID and no project/all"))
			return
		}
	default:
		fatal(errors.New("unknown candidates subcommand"))
		return
	}
	if (sub == "approve" || sub == "reject" || sub == "revive") && (expected == "" || reason == "") {
		fatal(errors.New("operator decision requires --expected SNAPSHOT_SHA256 --reason TEXT"))
		return
	}
	if (sub == "list" || sub == "pending" || sub == "show") && shouldOpenStoreReadOnly(cfg) {
		cfg.ReadOnly = true
	}
	s, err := storeNew(cfg)
	if err != nil {
		fatal(err)
		return
	}
	defer s.Close()
	if sub == "approve" || sub == "reject" || sub == "revive" {
		candidate, err := s.GetMemoryCandidate(id)
		if err != nil {
			fatal(candidateLookupError(err, id))
			return
		}
		if _, err := resolveCLIWriteOwner(s, candidate.Project); err != nil {
			fatal(err)
			return
		}
	}
	var result any
	switch sub {
	case "list":
		queryStatus := status
		if queryStatus == "" {
			queryStatus = store.CandidateStatusReview
		}
		if queryStatus == "all" {
			queryStatus = ""
		}
		candidates, err := s.ListMemoryCandidates(project, queryStatus, limit)
		if err != nil {
			fatal(err)
			return
		}
		if stats, statsErr := s.CandidateReviewStats(project, time.Now().UTC()); statsErr == nil {
			fmt.Fprintf(os.Stderr, "admission policy: %s | pending: %d (overdue: %d, expired: %d)\n", s.CandidateAdmissionMode(), stats.PendingTotal, stats.OverdueTotal, stats.ExpiredTotal)
		} else {
			fmt.Fprintf(os.Stderr, "admission policy: %s\n", s.CandidateAdmissionMode())
		}
		index := make([]map[string]any, 0, len(candidates))
		for _, c := range candidates {
			digest, err := store.MemoryCandidateDigest(&c)
			if err != nil {
				fatal(err)
				return
			}
			preview := []rune(c.Statement)
			if len(preview) > 64 {
				preview = preview[:64]
			}
			index = append(index, map[string]any{"id": c.SyncID, "category": c.Category, "project": c.Project, "session_origin": c.SessionOrigin, "preview": string(preview), "expires_at": c.ExpiresAt, "snapshot_sha256": digest})
		}
		result = index
	case "pending":
		summary, err := s.PendingCandidateSummary(project, category, limit, time.Now().UTC())
		if err != nil {
			fatal(err)
			return
		}
		if !options.Flags["--json"] {
			renderPendingCandidateSummary(summary)
			return
		}
		result = summary
	case "show":
		c, err := s.GetMemoryCandidate(id)
		if err != nil {
			fatal(candidateLookupError(err, id))
			return
		}
		digest, err := store.MemoryCandidateDigest(c)
		if err != nil {
			fatal(err)
			return
		}
		result = map[string]any{"candidate": c, "snapshot_sha256": digest, "evidence_status": "unverified_claims_until_operator_review"}
	case "approve":
		obs, err := s.ApproveMemoryCandidate(id, expected, reason)
		if err != nil {
			fatal(candidateLookupError(err, id))
			return
		}
		result = map[string]any{"candidate_id": id, "observation_id": obs.ID, "observation_sync_id": obs.SyncID, "status": "approved"}
	case "reject":
		if err := s.RejectMemoryCandidateChecked(id, expected, reason); err != nil {
			fatal(candidateLookupError(err, id))
			return
		}
		result = map[string]any{"candidate_id": id, "status": "rejected"}
	case "revive":
		if _, err := s.ReviveMemoryCandidateChecked(id, expected, reason); err != nil {
			fatal(candidateLookupError(err, id))
			return
		}
		result = map[string]any{"candidate_id": id, "status": "review", "expires_at": "extended"}
	case "sweep":
		swept, err := s.AdmitPendingMemoryCandidates()
		if err != nil {
			fatal(err)
			return
		}
		result = swept
	default:
		fatal(errors.New("unknown candidates subcommand"))
		return
	}
	out, err := jsonMarshalIndent(result, "", "  ")
	if err != nil {
		fatal(err)
		return
	}
	fmt.Println(string(out))
}

func renderPendingCandidateSummary(summary store.PendingCandidateSummary) {
	fmt.Printf("Pending candidates: %d (overdue: %d, due_within_24h: %d, expired: %d) | admission policy: %s\n",
		summary.PendingTotal, summary.OverdueTotal, summary.DueWithin24h, summary.ExpiredTotal, summary.AdmissionMode)
	for i, item := range summary.Items {
		status := ""
		if item.Overdue {
			status = " [OVERDUE]"
		}
		fmt.Printf("%d. [%s] %s\n", i+1, item.Category, item.Title)
		fmt.Printf("   id: %s | project: %s | expires_at: %s%s\n", item.ID, item.Project, item.ExpiresAt, status)
		fmt.Printf("   preview: %s\n", item.Preview)
	}
}
