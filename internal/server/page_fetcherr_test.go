package server

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"
	"testing"
)

// The dashboard used to flatten EVERY fetchLive failure into a bare 502
// and nothing was ever logged, so an outage (lost auth, upstream 503, a
// truncated gzip read, a payload without rate_limit) looked identical to
// the user, to nginx access logs and to journalctl — undiagnosable by
// construction. These cases pin the classification on BOTH endpoints and
// the log line that makes the next outage diagnosable.
func TestFetchErrClassificationAndLogging(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		body       string
		authOK     bool
		wantStatus int
		wantErr    string
		wantLog    string
	}{
		{
			name: "upstream non-200 is 502 carrying the status", status: 503, body: "boom", authOK: true,
			wantStatus: http.StatusBadGateway, wantErr: "upstream status 503",
			wantLog: "usage fetch failed: upstream status 503",
		},
		{
			name: "unreadable auth file is 500, not a bare 502", status: 200, body: whamPlusBody, authOK: false,
			wantStatus: http.StatusInternalServerError, wantErr: "auth unavailable",
			wantLog: "usage fetch failed: auth load",
		},
		{
			name: "invalid upstream json keeps the generic 502", status: 200, body: "{ not json", authOK: true,
			wantStatus: http.StatusBadGateway, wantErr: "upstream request failed",
			wantLog: "usage fetch failed: parse usage json",
		},
		{
			// Regression coverage for an HTTP 200 payload missing rate_limit.
			name: "payload without rate_limit keeps the generic 502", status: 200, body: `{"plan_type":"plus"}`, authOK: true,
			wantStatus: http.StatusBadGateway, wantErr: "upstream request failed",
			wantLog: "usage fetch failed: usage json: missing rate_limit",
		},
	}
	paths := []struct {
		name string
		path string
	}{
		{"index", "/"},
		{"usage", "/usage"},
	}

	for _, tc := range cases {
		for _, p := range paths {
			t.Run(tc.name+"/"+p.name, func(t *testing.T) {
				srv, _ := setup(t, tc.status, tc.body, tc.authOK, nil)
				var logs bytes.Buffer
				old := log.Writer()
				log.SetOutput(&logs)
				t.Cleanup(func() { log.SetOutput(old) })
				resp, err := http.DefaultClient.Do(withAuth(srv.URL+p.path, "sekrit"))
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				raw, _ := io.ReadAll(resp.Body)
				if resp.StatusCode != tc.wantStatus {
					t.Errorf("status = %d, want %d (body %s)", resp.StatusCode, tc.wantStatus, raw)
				}
				var e map[string]string
				if err := json.Unmarshal(raw, &e); err != nil {
					t.Fatalf("response is not the JSON error envelope: %s", raw)
				}
				if e["error"] != tc.wantErr {
					t.Errorf("error = %q, want %q", e["error"], tc.wantErr)
				}
				if !strings.Contains(logs.String(), tc.wantLog) {
					t.Errorf("log does not contain %q; got: %s", tc.wantLog, logs.String())
				}
			})
		}
	}
}
