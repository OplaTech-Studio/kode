package openai_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm/openai"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

func TestBalance(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		base, answer  string
		status        int
		want, wantErr string
	}{
		"dollars as text":    {answer: `{"is_available":true,"balance_infos":[{"currency":"USD","total_balance":"0.43","granted_balance":"0.00","topped_up_balance":"0.43"}]}`, want: "$0.43"},
		"a number":           {answer: `{"balance_infos":[{"currency":"USD","total_balance":12}]}`, want: "$12.00"},
		"two currencies":     {base: "/v1", answer: `{"balance_infos":[{"currency":"CNY","total_balance":"110.00"},{"currency":"USD","total_balance":"1.5"}]}`, want: "110.00 CNY and $1.50"},
		"a wrong key":        {status: http.StatusUnauthorized, answer: `{"error":{"message":"sk-unit-test is wrong"}}`, wantErr: "GET /user/balance answered HTTP 401"},
		"no balance":         {answer: `{"is_available":false,"balance_infos":[]}`, wantErr: "no balance in the answer"},
		"an amount left out": {answer: `{"balance_infos":[{"currency":"USD"}]}`, wantErr: "not a balance"},
		"not JSON":           {answer: `<html>`, wantErr: "not a balance"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/user/balance" || r.Header.Get("Authorization") != "Bearer sk-unit-test" {
					t.Errorf("%s %s with key %t", r.Method, r.URL.Path, r.Header.Get("Authorization") != "")
				}
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
				_, _ = io.WriteString(w, tc.answer)
			}))
			t.Cleanup(srv.Close)
			client := openai.NewClient(openai.Options{Endpoint: stream.Endpoint{Protocol: config.ProtocolDeepSeek, BaseURL: srv.URL + tc.base, APIKey: config.NewSecret("sk-unit-test"), HTTPClient: httpclient.New()}})
			got, err := client.Balance(t.Context())
			if got != tc.want || (err != nil) != (tc.wantErr != "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("got %q, %v", got, err)
			}
			if err != nil && strings.Contains(err.Error(), "sk-unit-test") {
				t.Errorf("the key is in %v", err)
			}
		})
	}
}

func TestBalanceOfAGateway(t *testing.T) {
	t.Parallel()
	ends := time.Date(2026, 12, 27, 0, 36, 0, 0, time.Local)
	key := func(more string) string {
		return `{"code":true,"data":{"total_granted":10000000,"total_available":9729150,"unlimited_quota":false,"expires_at":` + more + `}}`
	}
	const unit = `{"success":true,"data":{"quota_per_unit":500000}}`
	for name, tc := range map[string]struct{ key, status, want string }{
		"a key that ends":         {key(strconv.FormatInt(ends.Unix(), 10)), unit, "$19.46 of $20.00, the key ends 27 Dec 00:36"},
		"one that does not":       {key("0"), unit, "$19.46 of $20.00"},
		"without a limit":         {`{"data":{"total_granted":0,"total_available":0,"unlimited_quota":true}}`, unit, ""},
		"nothing about the units": {key("0"), `{"data":{}}`, ""},
		"another provider":        {"", "", ""},
		"a page for people":       {"<html>", "<html>", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			answers := map[string]string{"/api/usage/token/": tc.key, "/api/status": tc.status}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if answers[r.URL.Path] == "" {
					w.WriteHeader(http.StatusNotFound)
				}
				_, _ = io.WriteString(w, answers[r.URL.Path])
			}))
			t.Cleanup(srv.Close)
			client := openai.NewClient(openai.Options{Endpoint: stream.Endpoint{Protocol: config.ProtocolOpenAI, BaseURL: srv.URL + "/v1", APIKey: config.NewSecret("sk-unit-test"), HTTPClient: httpclient.New()}})
			if got, err := client.Balance(t.Context()); got != tc.want || err != nil {
				t.Errorf("got %q, %v, want %q", got, err, tc.want)
			}
		})
	}
}
