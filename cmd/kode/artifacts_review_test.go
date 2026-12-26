package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/artifact"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// reviewRig stores a plan and returns the plan_submit reviewer over it, whose
// dialog the test answers key by key.
func reviewRig(t *testing.T, withTeamwork bool) (*keyFeed, planReviewer, artifact.Meta) {
	t.Helper()
	inst, _ := newArtifactRig(t)
	m, err := inst.Artifacts.Write(artifact.KindPlan, "cache-plan.md", "1. add the cache\n2. test it\n")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inst.Artifacts.SetStatus(m.ID, artifact.StatusSubmitted, ""); err != nil {
		t.Fatal(err)
	}
	feed := newKeyFeed(t)
	r := planReviewer{prompter: feed.prompter(), store: inst.Artifacts}
	if withTeamwork {
		// A teamwork session that is not scoping a specification reviews the
		// plan like any other.
		r.teamwork = func() *teamworkUI { return &teamworkUI{} }
	}
	return feed, r, m
}

// reviewResult is the answer ReviewPlan gave.
type reviewResult struct {
	dec artifact.Decision
	err error
}

// startReview runs ReviewPlan in the background so the test can answer the
// dialog it opens.
func startReview(t *testing.T, r planReviewer, m artifact.Meta) chan reviewResult {
	t.Helper()
	done := make(chan reviewResult, 1)
	go func() {
		dec, err := r.ReviewPlan(context.Background(), m)
		done <- reviewResult{dec, err}
	}()
	return done
}

func TestPlanReviewerWithoutATerminalRefusesAndSaysSo(t *testing.T) {
	t.Parallel()
	inst, _ := newArtifactRig(t)
	m, err := inst.Artifacts.Write(artifact.KindPlan, "cache-plan.md", "1. add the cache\n")
	if err != nil {
		t.Fatal(err)
	}
	p := ui.NewPrompter(ui.PrompterOptions{NonInteractive: true, Out: &bytes.Buffer{}, Styles: ui.NewStyles(true)})
	var told []string
	r := planReviewer{prompter: p, store: inst.Artifacts, notify: func(_ context.Context, text string) { told = append(told, text) }}
	if r.CanAnswer() {
		t.Fatal("a prompter without a terminal says it can review plans")
	}
	if _, err := r.ReviewPlan(context.Background(), m); err == nil || !strings.Contains(err.Error(), "no terminal to show the artifact on") {
		t.Fatalf("headless review error = %v", err)
	}
	if len(told) != 1 || told[0] != "plan_submit requires approval: cache-plan.md" {
		t.Fatalf("the user was told %q", told)
	}
}

func TestPlanReviewerTakesTheAnswerTheUserGives(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		teamwork   bool
		comment    bool
		keys       func(f *keyFeed)
		want       artifact.Outcome
		wantReason string
		wantMode   agent.Mode
	}{
		{
			name:     "approved",
			keys:     func(f *keyFeed) { f.press(t, "\r") },
			want:     artifact.OutcomeApproved,
			wantMode: agent.ModeAcceptEdits,
		},
		{
			// Under a teamwork session the same plan is still asked about.
			name:     "approved in a teamwork session",
			teamwork: true,
			keys: func(f *keyFeed) {
				f.press(t, "\x1b[B")
				f.press(t, "\r")
			},
			want:     artifact.OutcomeApproved,
			wantMode: agent.ModeAuto,
		},
		{
			name: "rejected with a reason",
			keys: func(f *keyFeed) {
				for range 5 {
					f.press(t, "\x1b[B")
				}
				f.press(t, "\r")
				f.press(t, "split it in two")
				f.press(t, "\r")
			},
			want:       artifact.OutcomeRejected,
			wantReason: "split it in two",
		},
		{
			name:    "changes requested with a comment",
			comment: true,
			keys: func(f *keyFeed) {
				for range 4 {
					f.press(t, "\x1b[B")
				}
				f.press(t, "\r")
			},
			want: artifact.OutcomeChangesRequested,
		},
		{
			// Asking for changes with nothing to send back returns to the
			// dialog; approving then still answers.
			name: "changes requested without a comment",
			keys: func(f *keyFeed) {
				for range 4 {
					f.press(t, "\x1b[B")
				}
				f.press(t, "\r")
				f.see(t, "no open comments to send: add one first")
				f.press(t, "\r")
			},
			want:     artifact.OutcomeApproved,
			wantMode: agent.ModeAcceptEdits,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			feed, r, m := reviewRig(t, tc.teamwork)
			if tc.comment {
				if _, err := r.store.Comment(m.ID, artifact.Comment{LineStart: 1, LineEnd: 1, Body: "why a cache?"}); err != nil {
					t.Fatal(err)
				}
			}
			done := startReview(t, r, m)
			// The plan is printed with its line numbers, then the dialog asks.
			feed.see(t, "cache-plan.md · plan · revision 1 · submitted")
			feed.see(t, "add the cache")
			feed.see(t, "Approve this plan?")
			feed.see(t, "1. Yes, auto-accept edits")
			tc.keys(feed)
			got := <-done
			if got.err != nil {
				t.Fatal(got.err)
			}
			if got.dec.Outcome != tc.want || got.dec.Reason != tc.wantReason || got.dec.Mode != tc.wantMode {
				t.Fatalf("decision = %+v, want %v (reason %q, mode %s)", got.dec, tc.want, tc.wantReason, tc.wantMode)
			}
		})
	}
}

// TestPlanReviewerReportsAPlanItCannotRead: the artifact's directory is gone
// between the submission and the review, so the reviewer has nothing to show.
func TestPlanReviewerReportsAPlanItCannotRead(t *testing.T) {
	t.Parallel()
	inst, _ := newArtifactRig(t)
	m, err := inst.Artifacts.Write(artifact.KindPlan, "gone.md", "1. add the cache\n")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(inst.Artifacts.Dir(), m.ID)); err != nil {
		t.Fatal(err)
	}
	feed := newKeyFeed(t)
	r := planReviewer{prompter: feed.prompter(), store: inst.Artifacts, teamwork: func() *teamworkUI { return &teamworkUI{} }}
	if _, err := r.ReviewPlan(context.Background(), m); err == nil || !strings.Contains(err.Error(), "artifact not found") {
		t.Fatalf("review of a missing plan error = %v", err)
	}
}

// TestPlanReviewerSendsAnUnrunnableTeamworkSpecBack: a plan submitted while
// /teamwork is waiting for a specification, and that no run could start from,
// is answered with what is missing instead of being offered for approval.
func TestPlanReviewerSendsAnUnrunnableTeamworkSpecBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	inst, _ := newArtifactRig(t)
	tw := newTeamworkForTest(t)
	if _, err := tw.command(ctx, "a shop with a cart"); err != nil {
		t.Fatal(err)
	}
	m, err := inst.Artifacts.Write(artifact.KindPlan, "teamwork shop.md", "# a plan without its front matter\n")
	if err != nil {
		t.Fatal(err)
	}
	feed := newKeyFeed(t)
	r := planReviewer{prompter: feed.prompter(), store: inst.Artifacts, teamwork: func() *teamworkUI { return tw }}
	dec, err := r.ReviewPlan(ctx, m)
	if err != nil {
		t.Fatal(err)
	}
	if dec.Outcome != artifact.OutcomeChangesRequested || !strings.Contains(dec.Reason, "kode cannot run this specification yet") ||
		!strings.Contains(dec.Reason, "must start with YAML") {
		t.Fatalf("decision = %+v", dec)
	}
	if feed.out.String() != "" {
		t.Fatalf("the user was asked about a specification that cannot run: %q", feed.out.String())
	}
}
