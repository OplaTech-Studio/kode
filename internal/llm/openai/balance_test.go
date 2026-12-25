package openai_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm/openai"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
)

func TestBalance(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		protocol, base, answer string
		status                 int
		want, wantErr          string
	}{
		"dollars as text":    {answer: `{"is_available":true,"balance_infos":[{"currency":"USD","total_balance":"0.43","granted_balance":"0.00","topped_up_balance":"0.43"}]}`, want: "$0.43"},
		"a number":           {answer: `{"balance_infos":[{"currency":"USD","total_balance":12}]}`, want: "$12.00"},
		"two currencies":     {base: "/v1", answer: `{"balance_infos":[{"currency":"CNY","total_balance":"110.00"},{"currency":"USD","total_balance":"1.5"}]}`, want: "110.00 CNY and $1.50"},
		"a wrong key":        {status: http.StatusUnauthorized, answer: `{"error":{"message":"sk-unit-test is wrong"}}`, wantErr: "GET /user/balance answered HTTP 401"},
		"no balance":         {answer: `{"is_available":false,"balance_infos":[]}`, wantErr: "no balance in the answer"},
		"an amount left out": {answer: `{"balance_infos":[{"currency":"USD"}]}`, wantErr: "not a balance"},
		"not JSON":           {answer: `<html>`, wantErr: "not a balance"},
		"another provider":   {protocol: config.ProtocolOpenAI, status: http.StatusTeapot},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.protocol != "" {
					t.Errorf("%s is asked for %s", tc.protocol, r.URL.Path)
				}
				if r.Method != http.MethodGet || r.URL.Path != "/user/balance" || r.Header.Get("Authorization") != "Bearer sk-unit-test" {
					t.Errorf("%s %s with key %t", r.Method, r.URL.Path, r.Header.Get("Authorization") != "")
				}
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
				_, _ = io.WriteString(w, tc.answer)
			}))
			t.Cleanup(srv.Close)
			protocol := tc.protocol
			if protocol == "" {
				protocol = config.ProtocolDeepSeek
			}
			client := openai.NewClient(openai.Options{Endpoint: stream.Endpoint{Protocol: protocol, BaseURL: srv.URL + tc.base, APIKey: config.NewSecret("sk-unit-test"), HTTPClient: httpclient.New()}})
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
