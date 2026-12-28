package signin_test

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/signin"
)

// A sign-in address must not send the answer in the clear or carry a host that
// is not what it looks like.
func TestPlainURLRefusesUnsafeAddresses(t *testing.T) {
	t.Parallel()

	bad := []string{
		"http://auth.example/authorize",
		"https://user:pass@auth.example/authorize",
		"https://auth.example/authorize#frag",
		"https://auth.exämple/authorize",
		"::not a url",
	}
	for _, raw := range bad {
		if got, err := signin.PlainURL(raw); err == nil || got != nil {
			t.Errorf("PlainURL(%q) = %v, %v; want refused", raw, got, err)
		}
	}
	good := "https://auth.example/authorize?x=1"
	if got, err := signin.PlainURL(good); err != nil || got.String() != good {
		t.Errorf("PlainURL(%q) = %v, %v", good, got, err)
	}
}

// Ask refuses a sign-in address that PlainURL would refuse, before any request
// leaves this machine.
func TestAskRefusesUnsafeAddressBeforeSending(t *testing.T) {
	t.Parallel()

	w := signin.Web{UserAgent: "kode"}
	var out map[string]string
	err := w.Ask(t.Context(), httpclient.WebRequest{URL: "http://auth.example/token"}, &out)
	if err == nil || !strings.Contains(err.Error(), "not https") {
		t.Errorf("Ask(http URL) = %v, want the https refusal", err)
	}
}

// BasicAuth carries the client id and secret of a token request in a form the
// standard can split again, even when either holds a colon or a space.
func TestBasicAuthEscapesClientCredentials(t *testing.T) {
	t.Parallel()

	id, secret := "client id:one", "sec:ret two/+="
	encoded := signin.BasicAuth(config.SignIn{ClientID: id, ClientSecret: config.NewSecret(secret)})
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("BasicAuth is not base64: %v", err)
	}
	first, second, ok := strings.Cut(string(decoded), ":")
	if !ok {
		t.Fatalf("BasicAuth has no colon: %q", decoded)
	}
	gotID, err := url.QueryUnescape(first)
	if err != nil || gotID != id {
		t.Errorf("client id = %q (%v), want %q", gotID, err, id)
	}
	gotSecret, err := url.QueryUnescape(second)
	if err != nil || gotSecret != secret {
		t.Errorf("client secret = %q (%v), want %q", gotSecret, err, secret)
	}
}

func TestAttemptPageOmitsEmptyExtrasAndRefusesBadURL(t *testing.T) {
	t.Parallel()

	if _, err := (signin.Attempt{}).Page("https://[::1", "client", nil); err == nil {
		t.Error("Page accepted a malformed authorize URL")
	}
	page, err := (signin.Attempt{}).Page("https://auth.example/authorize", "client", map[string]string{"empty": "", "scope": "openid"})
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(page)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Has("empty") {
		t.Errorf("empty extra parameter reached the page: %v", q)
	}
	if q.Get("scope") != "openid" || q.Get("client_id") != "client" || q.Get("response_type") != "code" {
		t.Errorf("page query = %v", q)
	}
}

// Any page open in the browser can hit the callback listener: only the path
// with the state of this attempt is answered, and the first answer counts.
func TestVisitListenerRefusesOtherRequestsAndTakesOneAnswer(t *testing.T) {
	t.Parallel()

	var gotAttempt signin.Attempt
	open := func(ctx context.Context, address string) {
		u, err := url.Parse(address)
		if err != nil {
			t.Errorf("Page address %q: %v", address, err)
			return
		}
		q := u.Query()
		redirect := q.Get("redirect_uri")
		parsed, err := url.Parse(redirect)
		if err != nil {
			t.Errorf("redirect_uri %q: %v", redirect, err)
			return
		}
		client := &http.Client{Timeout: 5 * time.Second}
		do := func(method, path, state string) (int, http.Header, string) {
			t.Helper()
			target := parsed.Scheme + "://" + parsed.Host + path
			if state != "" {
				target += "?state=" + url.QueryEscape(state) + "&code=the-code"
			}
			req, err := http.NewRequestWithContext(ctx, method, target, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("%s %s: %v", method, target, err)
			}
			defer func() { _ = resp.Body.Close() }()
			body, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, resp.Header, string(body)
		}
		if code, _, _ := do(http.MethodGet, "/elsewhere", q.Get("state")); code != http.StatusNotFound {
			t.Errorf("other path = %d, want 404", code)
		}
		if code, _, _ := do(http.MethodPost, parsed.Path, q.Get("state")); code != http.StatusNotFound {
			t.Errorf("POST to callback = %d, want 404", code)
		}
		if code, _, body := do(http.MethodGet, parsed.Path, "not-the-state"); code != http.StatusBadRequest || !strings.Contains(body, "not waiting") {
			t.Errorf("wrong state = %d %q, want 400 refusal", code, body)
		}
		code, header, body := do(http.MethodGet, parsed.Path, q.Get("state"))
		if code != http.StatusOK || !strings.Contains(body, "go back to the terminal") {
			t.Errorf("right state = %d %q, want the answer page", code, body)
		}
		if header.Get("Cache-Control") != "no-store" || header.Get("Content-Security-Policy") != "default-src 'none'" {
			t.Errorf("answer headers = %v", header)
		}
	}
	attempt, answer, err := signin.Visit(t.Context(), 0, func(a signin.Attempt) (string, error) {
		gotAttempt = a
		return a.Page("https://auth.example/authorize", "client", nil)
	}, open)
	if err != nil {
		t.Fatalf("Visit: %v", err)
	}
	if gotAttempt.Redirect == "" || answer.Get("code") != "the-code" || attempt.Redirect != gotAttempt.Redirect {
		t.Errorf("attempt = %+v, answer = %v", attempt, answer)
	}
}

func TestVisitReportsListenAndPageFailures(t *testing.T) {
	t.Parallel()

	t.Run("port in use", func(t *testing.T) {
		ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ln.Close() }()
		addr := ln.Addr().String()
		port, err := strconv.Atoi(addr[strings.LastIndex(addr, ":")+1:])
		if err != nil {
			t.Fatal(err)
		}
		opened := false
		_, _, err = signin.Visit(t.Context(), port, func(signin.Attempt) (string, error) {
			return "https://auth.example/authorize", nil
		}, func(context.Context, string) { opened = true })
		if err == nil || opened {
			t.Errorf("Visit on a busy port = %v, opened %v; want refusal before opening", err, opened)
		}
	})
	t.Run("page cannot be built", func(t *testing.T) {
		pageErr := errors.New("no page")
		opened := false
		_, _, err := signin.Visit(t.Context(), 0, func(signin.Attempt) (string, error) {
			return "", pageErr
		}, func(context.Context, string) { opened = true })
		if !errors.Is(err, pageErr) || opened {
			t.Errorf("Visit with failing page = %v, opened %v", err, opened)
		}
	})
}

// When the caller gives up, Visit stops waiting instead of holding the listener.
func TestVisitStopsWhenCallerGivesUp(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, _, err := signin.Visit(ctx, 0, func(a signin.Attempt) (string, error) {
		return a.Page("https://auth.example/authorize", "client", nil)
	}, func(context.Context, string) {
		cancel()
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Visit after cancel = %v, want context.Canceled", err)
	}
}
