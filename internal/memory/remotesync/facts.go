package remotesync

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"time"

	"github.com/OplaTech-Studio/kode/internal/memory"
)

const (
	// featureFacts is a server that stores a fact as it is, under the id that
	// kode gave it, without an LLM that reads it out of a sentence.
	featureFacts = "facts"
	factsPerPush = 25
	// FactsTimeout bounds a request with facts: the server embeds them meanwhile.
	FactsTimeout = 30 * time.Second
)

type wireFact struct {
	ID        string     `json:"id"`
	Subject   string     `json:"subject"`
	Relation  string     `json:"relation"`
	Object    string     `json:"object"`
	Fact      string     `json:"fact"`
	ValidAt   time.Time  `json:"valid_at"`
	InvalidAt *time.Time `json:"invalid_at"`
	Source    string     `json:"source"`
}

// AddFacts stores facts, or changes those that it has by their id (POST /facts).
func (c *Client) AddFacts(ctx context.Context, projectID string, facts []memory.ServerFact) error {
	wire := make([]wireFact, len(facts))
	for i, f := range facts {
		wire[i] = wireFact{
			ID: f.UUID, Subject: f.Source, Relation: f.Relation, Object: f.Target,
			Fact: f.Fact, ValidAt: f.ValidAt, InvalidAt: f.InvalidAt, Source: "kode",
		}
	}
	patient := *c
	patient.timeout = max(c.timeout, FactsTimeout)
	return patient.DoJSON(ctx, http.MethodPost, "/facts", map[string]any{"project_id": projectID, "facts": wire}, nil)
}

func (s *Syncer) takesFacts() bool { return slices.Contains(s.server.Features, featureFacts) }

// pushLocked brings the server up to date. s.mu is held.
func (s *Syncer) pushLocked(ctx context.Context, key, projectID string) error {
	if s.takesFacts() {
		if err := s.pushFactsLocked(ctx, key, projectID); err != nil {
			return err
		}
		if err := s.store.DropFactEpisodes(ctx, key); err != nil {
			return err
		}
	}
	return s.pushOutboxLocked(ctx, key, projectID)
}

func (s *Syncer) pushFactsLocked(ctx context.Context, key, projectID string) error {
	for {
		facts, err := s.store.UnsentFacts(ctx, key, factsPerPush)
		if err != nil || len(facts) == 0 {
			return err
		}
		if err := s.sendFactsLocked(ctx, projectID, facts); err != nil {
			return err
		}
	}
}

// sendFactsLocked sends facts and notes that they are there. One that the server
// refuses for good stays on this machine and does not keep the others back.
func (s *Syncer) sendFactsLocked(ctx context.Context, projectID string, facts []memory.ServerFact) error {
	if err := s.store.FactsLeave(ctx, facts, true); err != nil {
		return err
	}
	err := s.client.AddFacts(ctx, projectID, facts)
	code := statusCode(err)
	if err != nil && (neverLeft(err) || code != 0 && code < http.StatusInternalServerError) {
		if err := s.store.FactsLeave(ctx, facts, false); err != nil {
			return err
		}
	}
	switch {
	case err == nil:
	case code == http.StatusNotFound:
		// The project is gone on the server: provision it again next run.
		s.ensuredProjectKey = ""
		return fmt.Errorf("send facts: %w", err)
	case code == http.StatusUnauthorized, code == http.StatusForbidden, !isPermanentStatus(code):
		return fmt.Errorf("send facts: %w", err)
	case len(facts) > 1:
		for i := range facts {
			if err := s.sendFactsLocked(ctx, projectID, facts[i:i+1]); err != nil {
				return err
			}
		}
		return nil
	default:
		if s.onError != nil {
			s.onError(fmt.Errorf("the memory server refused fact %s: %w", facts[0].UUID, err))
		}
		return s.store.FactsRefused(ctx, facts)
	}
	return s.store.FactsSent(ctx, facts)
}

// neverLeft reports whether err says that no request reached the server.
func neverLeft(err error) bool {
	var op *net.OpError
	return errors.Is(err, errMissingAPIKey) || errors.As(err, &op) && op.Op == "dial"
}
