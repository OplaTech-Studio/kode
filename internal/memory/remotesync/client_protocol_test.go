package remotesync_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/memory"
	"github.com/OplaTech-Studio/kode/internal/memory/remotesync"
)

// newTestClient points a REST client at an httptest server holding handler.
func newTestClient(t *testing.T, handler http.HandlerFunc) *remotesync.Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return remotesync.NewClient(remotesync.ClientOptions{BaseURL: srv.URL, APIKey: config.NewSecret("mz-test-key")})
}

func TestAddEpisodeSendsWhenTheRowWasRecordedAndItsSession(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var bodies []map[string]any
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/memory/add" {
			http.Error(w, "wrong route "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer mz-test-key" {
			http.Error(w, "missing bearer key", http.StatusUnauthorized)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"status":"success","job_id":"job"}`))
	})

	ctx := t.Context()
	before := time.Now().UTC().Truncate(time.Second)
	if err := client.AddEpisode(ctx, "kode-proj", memory.OutboxEntry{JobID: "job-now", Message: "fact without a time", SessionID: "sess-7"}); err != nil {
		t.Fatalf("AddEpisode without a recorded time: %v", err)
	}
	after := time.Now().UTC()
	recorded := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	if err := client.AddEpisode(ctx, "kode-proj", memory.OutboxEntry{JobID: "job-timed", Message: "fact with a time", CreatedAt: recorded}); err != nil {
		t.Fatalf("AddEpisode with a recorded time: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("POST /memory/add bodies = %d, want 2", len(bodies))
	}
	first, second := bodies[0], bodies[1]
	if first["project_id"] != "kode-proj" || first["job_id"] != "job-now" || first["message"] != "fact without a time" || first["role"] != "assistant" {
		t.Errorf("body = %v, want the project, job, message and the assistant role", first)
	}
	if first["session_id"] != "sess-7" {
		t.Errorf("session_id = %v, want sess-7", first["session_id"])
	}
	stamp, err := time.Parse(time.RFC3339, fmt.Sprint(first["timestamp"]))
	if err != nil {
		t.Fatalf("timestamp %v is not RFC3339: %v", first["timestamp"], err)
	}
	if stamp.Before(before) || stamp.After(after.Add(time.Second)) {
		t.Errorf("timestamp of a row without a recorded time = %s, want about now (%s..%s)", stamp, before, after)
	}
	if _, sent := second["session_id"]; sent {
		t.Errorf("a row without a session sent session_id: %v", second)
	}
	if second["job_id"] != "job-timed" || second["timestamp"] != "2026-12-15T08:00:00Z" {
		t.Errorf("job and timestamp of a recorded row = %v, %v; want job-timed and the recorded time in UTC", second["job_id"], second["timestamp"])
	}
}

func TestInvalidateEdgeRefusesAnEdgeWithoutAUUID(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	requests := 0
	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		_, _ = w.Write([]byte(`{"status":"success"}`))
	})
	for _, bad := range []string{"", "   ", "\t\n"} {
		err := client.InvalidateEdge(t.Context(), bad, "")
		if err == nil || !strings.Contains(err.Error(), "uuid is required") {
			t.Errorf("InvalidateEdge(%q) = %v, want the missing uuid refusal", bad, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if requests != 0 {
		t.Fatalf("the server saw %d requests for an edge without a uuid", requests)
	}
}

func TestDoJSONRefusesAnEmptyURLAndAMissingKeyOutsideLoopback(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	noURL := remotesync.NewClient(remotesync.ClientOptions{APIKey: config.NewSecret("mz-test-key")})
	if _, err := noURL.EnsureProject(ctx, "kode-proj", "name"); err == nil || !strings.Contains(err.Error(), "remote.url is empty") {
		t.Errorf("EnsureProject without a URL = %v, want the empty remote.url refusal", err)
	}

	keyless := remotesync.NewClient(remotesync.ClientOptions{BaseURL: "https://memory.example.com/"})
	_, err := keyless.EnsureProject(ctx, "kode-proj", "name")
	if err == nil || !strings.Contains(err.Error(), "missing API key") || !strings.Contains(err.Error(), "https://memory.example.com") || !strings.Contains(err.Error(), "KODE_REMOTE_API_KEY") {
		t.Errorf("EnsureProject without a key = %v, want the missing key naming the server and KODE_REMOTE_API_KEY", err)
	}

	named := remotesync.NewClient(remotesync.ClientOptions{BaseURL: "https://memory.example.com", APIKeyEnv: "KODE_TEST_REMOTE_KEY"})
	_, err = named.EnsureProject(ctx, "kode-proj", "name")
	if err == nil || !strings.Contains(err.Error(), "KODE_TEST_REMOTE_KEY") || strings.Contains(err.Error(), "KODE_REMOTE_API_KEY") {
		t.Errorf("EnsureProject with api_key_env = %v, want the configured variable named instead of the default", err)
	}
}

func TestDoJSONReportsUnusableRequestsAndAnswers(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("a body that cannot be encoded", func(t *testing.T) {
		t.Parallel()
		client := remotesync.NewClient(remotesync.ClientOptions{BaseURL: "https://memory.example.com", APIKey: config.NewSecret("mz-test-key")})
		err := client.DoJSON(ctx, http.MethodPost, "/memory/add", map[string]any{"bad": make(chan int)}, nil)
		if err == nil || !strings.Contains(err.Error(), "marshal request") {
			t.Fatalf("DoJSON with a channel in the body = %v, want a marshal failure", err)
		}
	})

	t.Run("a base URL that cannot form a request", func(t *testing.T) {
		t.Parallel()
		client := remotesync.NewClient(remotesync.ClientOptions{BaseURL: "://bad", APIKey: config.NewSecret("mz-test-key")})
		err := client.DoJSON(ctx, http.MethodGet, "/projects", nil, nil)
		if err == nil || !strings.Contains(err.Error(), "build request") {
			t.Fatalf("DoJSON with an unusable base URL = %v, want a build request failure", err)
		}
	})

	t.Run("a connection that ends before the promised body", func(t *testing.T) {
		t.Parallel()
		client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			conn, buf, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 64\r\n\r\n{\"status\":")
			_ = buf.Flush()
			_ = conn.Close()
		})
		err := client.DoJSON(ctx, http.MethodGet, "/projects/kode-p1/facts/snapshot", nil, nil)
		if err == nil || !strings.Contains(err.Error(), "read response") {
			t.Fatalf("DoJSON over a cut connection = %v, want a read response failure", err)
		}
	})

	t.Run("a response body over the limit", func(t *testing.T) {
		t.Parallel()
		const tooMuch = 4<<20 + 1
		client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(bytes.Repeat([]byte("a"), tooMuch))
		})
		err := client.DoJSON(ctx, http.MethodGet, "/projects/kode-p1/facts/snapshot", nil, nil)
		if !errors.Is(err, httpclient.ErrBodyTooLarge) {
			t.Fatalf("DoJSON over the 4 MiB body cap = %v, want ErrBodyTooLarge", err)
		}
	})

	t.Run("a long error body is cut at 256 runes", func(t *testing.T) {
		t.Parallel()
		client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, strings.Repeat("é", 300), http.StatusInternalServerError)
		})
		err := client.DoJSON(ctx, http.MethodGet, "/projects", nil, nil)
		var se *httpclient.StatusError
		if !errors.As(err, &se) || se.StatusCode != http.StatusInternalServerError {
			t.Fatalf("DoJSON over a 500 = %v, want the status error", err)
		}
		if want := strings.Repeat("é", 256); se.Body != want {
			t.Errorf("error body = %q (%d runes), want the first 256 runes of the answer", se.Body, len([]rune(se.Body)))
		}
	})

	t.Run("a success body that is not JSON", func(t *testing.T) {
		t.Parallel()
		client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"feed_after":`))
		})
		page, err := client.FetchSnapshotPage(ctx, "kode-p1", "", 10)
		if err == nil || !strings.Contains(err.Error(), "decode response") {
			t.Fatalf("FetchSnapshotPage over a cut JSON body = %v, want a decode failure", err)
		}
		if page.NextCursor != "" || page.FeedAfter != nil || page.Facts != nil {
			t.Errorf("FetchSnapshotPage returned %+v with an error, want nothing", page)
		}
	})
}

func TestFetchSnapshotPageSendsPagingAndMapsFacts(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var got url.Values
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/projects/kode-p1/facts/snapshot" {
			http.Error(w, "wrong route "+r.URL.Path, http.StatusNotFound)
			return
		}
		mu.Lock()
		got = r.URL.Query()
		mu.Unlock()
		_, _ = w.Write([]byte(`{
			"status": "success",
			"feed_after": 7,
			"next_cursor": "  page-2  ",
			"facts": [
				{"uuid": " svc-kafka ", "name": "USES", "fact": "Svc uses Kafka", "source": " Svc ", "target": "Kafka",
				 "created_at": "2026-12-15T08:00:00Z", "valid_at": "not a time"},
				{"uuid": "svc-host", "name": "ON", "fact": "Svc runs on Host", "source": "Svc", "target": "Host",
				 "created_at": "2026-12-15T08:00:00Z", "valid_at": "2026-12-15T08:00:00", "expired_at": "2026-12-16T09:30:00Z"},
				{"uuid": "", "name": "ORPHAN", "fact": "no uuid", "source": "A", "target": "B"},
				{"uuid": "no-source", "name": "ORPHAN", "fact": "no source", "source": "   ", "target": "B"}
			]
		}`))
	})

	page, err := client.FetchSnapshotPage(t.Context(), "kode-p1", "page-1", 0)
	if err != nil {
		t.Fatalf("FetchSnapshotPage: %v", err)
	}
	mu.Lock()
	query := got
	mu.Unlock()
	if query.Get("limit") != "500" {
		t.Errorf("limit = %q for a zero limit argument, want the default 500", query.Get("limit"))
	}
	if query.Get("cursor") != "page-1" {
		t.Errorf("cursor = %q, want page-1", query.Get("cursor"))
	}
	if page.FeedAfter == nil || *page.FeedAfter != 7 {
		t.Errorf("FeedAfter = %v, want 7", page.FeedAfter)
	}
	if page.NextCursor != "page-2" {
		t.Errorf("NextCursor = %q, want the trimmed page-2", page.NextCursor)
	}
	if len(page.Facts) != 2 {
		t.Fatalf("facts = %+v, want the two complete ones only", page.Facts)
	}
	created := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	first := page.Facts[0]
	if first.UUID != "svc-kafka" || first.Source != "Svc" || first.Target != "Kafka" || first.Relation != "USES" || first.Fact != "Svc uses Kafka" {
		t.Errorf("first fact = %+v, want the trimmed fields", first)
	}
	if !first.ValidAt.Equal(created) || first.InvalidAt != nil {
		t.Errorf("first fact times = valid %s, invalid %v; want the created time and no invalidation", first.ValidAt, first.InvalidAt)
	}
	expired := time.Date(2026, 12, 16, 9, 30, 0, 0, time.UTC)
	second := page.Facts[1]
	if !second.ValidAt.Equal(created) || second.InvalidAt == nil || !second.InvalidAt.Equal(expired) {
		t.Errorf("second fact times = valid %s, invalid %v; want valid %s and invalidated at the expired time %s", second.ValidAt, second.InvalidAt, created, expired)
	}
}

func TestFetchFeedPageSendsTheAfterPositionAndMapsChanges(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var got url.Values
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/projects/kode-p1/facts/feed" {
			http.Error(w, "wrong route "+r.URL.Path, http.StatusNotFound)
			return
		}
		mu.Lock()
		got = r.URL.Query()
		mu.Unlock()
		_, _ = w.Write([]byte(`{
			"status": "success",
			"next_after": 15,
			"has_more": true,
			"changes": [
				{"seq": 13, "op": "upsert", "uuid": "u-1", "fact": {"uuid": "u-1", "name": "USES", "fact": "Svc uses Kafka", "source": "Svc", "target": "Kafka", "created_at": "2026-12-15T08:00:00Z", "valid_at": "Present", "invalid_at": "None"}},
				{"seq": 14, "op": "delete", "uuid": " u-2 ", "fact": null},
				{"seq": 15, "op": "reset", "uuid": null, "fact": null}
			]
		}`))
	})

	page, err := client.FetchFeedPage(t.Context(), "kode-p1", 12, 0)
	if err != nil {
		t.Fatalf("FetchFeedPage: %v", err)
	}
	mu.Lock()
	query := got
	mu.Unlock()
	if query.Get("limit") != "500" {
		t.Errorf("limit = %q for a zero limit argument, want the default 500", query.Get("limit"))
	}
	if query.Get("after") != "12" {
		t.Errorf("after = %q, want 12", query.Get("after"))
	}
	if page.NextAfter != 15 || !page.HasMore {
		t.Errorf("page = %+v, want NextAfter 15 and more to come", page)
	}
	if len(page.Changes) != 3 {
		t.Fatalf("changes = %+v, want 3", page.Changes)
	}
	created := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	upsert := page.Changes[0]
	if upsert.Seq != 13 || upsert.Op != "upsert" || upsert.UUID != "u-1" || upsert.Fact == nil {
		t.Fatalf("upsert = %+v, want seq 13 with its fact", upsert)
	}
	if !upsert.Fact.ValidAt.Equal(created) || upsert.Fact.InvalidAt != nil {
		t.Errorf("upsert fact times = valid %s, invalid %v; want the created time and no invalidation", upsert.Fact.ValidAt, upsert.Fact.InvalidAt)
	}
	if del := page.Changes[1]; del.Seq != 14 || del.Op != "delete" || del.UUID != "u-2" || del.Fact != nil {
		t.Errorf("delete = %+v, want seq 14 on the trimmed uuid with no fact", del)
	}
	if reset := page.Changes[2]; reset.Seq != 15 || reset.Op != "reset" || reset.UUID != "" || reset.Fact != nil {
		t.Errorf("reset = %+v, want seq 15 with nothing else", reset)
	}
}

func TestFetchSnapshotAndFeedReportAServerError(t *testing.T) {
	t.Parallel()

	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"detail":"server on fire"}`, http.StatusInternalServerError)
	})
	snapshot, err := client.FetchSnapshotPage(t.Context(), "kode-p1", "", 50)
	var se *httpclient.StatusError
	if !errors.As(err, &se) || se.StatusCode != http.StatusInternalServerError {
		t.Fatalf("FetchSnapshotPage err = %v, want the 500 status", err)
	}
	if snapshot.NextCursor != "" || snapshot.FeedAfter != nil || snapshot.Facts != nil {
		t.Errorf("FetchSnapshotPage returned %+v with an error, want nothing", snapshot)
	}
	feed, err := client.FetchFeedPage(t.Context(), "kode-p1", 0, 50)
	if !errors.As(err, &se) || se.StatusCode != http.StatusInternalServerError {
		t.Fatalf("FetchFeedPage err = %v, want the 500 status", err)
	}
	if feed.NextAfter != 0 || feed.HasMore || feed.Changes != nil {
		t.Errorf("FetchFeedPage returned %+v with an error, want nothing", feed)
	}
}
