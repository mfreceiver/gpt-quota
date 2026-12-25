package meter

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestModelsResponseBudgetRealHTTP(t *testing.T) {
	old := modelsResponseCap
	modelsResponseCap = 128
	t.Cleanup(func() { modelsResponseCap = old })

	large := []byte(`{"data":[{"id":"future","padding":"` + strings.Repeat("x", 8192) + `"}],"tail":"complete"}`)
	small := []byte(`{"data":[{"id":"example-model-5-alpha"}]}`)
	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	if _, err := zw.Write(small); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("case") {
		case "large-length":
			w.Header().Set("Content-Length", strconv.Itoa(len(large)))
			w.Write(large) //nolint:errcheck
		case "large-stream":
			w.Write(large[:256]) //nolint:errcheck
			w.(http.Flusher).Flush()
			w.Write(large[256:]) //nolint:errcheck
		case "error":
			w.Header().Set("Content-Length", strconv.Itoa(len(small)))
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write(small) //nolint:errcheck
		case "compressed", "compressed-no-accept":
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Length", strconv.Itoa(compressed.Len()))
			w.Write(compressed.Bytes()) //nolint:errcheck
		case "invalid":
			io.WriteString(w, "not json") //nolint:errcheck
		default:
			w.Header().Set("Content-Length", strconv.Itoa(len(small)))
			w.Write(small) //nolint:errcheck
		}
	}))
	defer up.Close()
	p, _ := newTestProxy(t, up)
	proxy := httptest.NewServer(p.Handler())
	defer proxy.Close()

	for _, tc := range []struct {
		name          string
		status        int
		want          []byte
		contentLength int64
	}{
		{"large-length", http.StatusOK, large, int64(len(large))},
		{"large-stream", http.StatusOK, large, -1},
		{"error", http.StatusServiceUnavailable, small, int64(len(small))},
		{"compressed", http.StatusOK, compressed.Bytes(), int64(compressed.Len())},
		{"compressed-no-accept", http.StatusOK, compressed.Bytes(), int64(compressed.Len())},
		{"invalid", http.StatusOK, []byte("not json"), int64(len("not json"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, proxy.URL+"/v1/models?case="+tc.name, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.name != "compressed-no-accept" {
				req.Header.Set("Accept-Encoding", "gzip")
			}
			client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
			defer client.CloseIdleConnections()
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tc.status || !bytes.Equal(body, tc.want) || resp.ContentLength != tc.contentLength {
				t.Errorf("status=%d length=%d bytes=%d; want status=%d length=%d bytes=%d", resp.StatusCode, resp.ContentLength, len(body), tc.status, tc.contentLength, len(tc.want))
			}
			if strings.HasPrefix(tc.name, "compressed") && resp.Header.Get("Content-Encoding") != "gzip" {
				t.Error("lost gzip encoding")
			}
		})
	}

	resp, err := http.Get(proxy.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.ContentLength != int64(len(body)) {
		t.Errorf("augmented Content-Length = %d, actual %d", resp.ContentLength, len(body))
	}
	var result struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, model := range result.Data {
		if model.ID == "example-alias-alpha" {
			found = true
		}
	}
	if !found {
		t.Errorf("missing appended alias: %s", body)
	}
}

func TestModelsEventStreamIsNotBuffered(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: ready\n\n") //nolint:errcheck
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer up.Close()
	p, _ := newTestProxy(t, up)
	proxy := httptest.NewServer(p.Handler())
	defer proxy.Close()
	defer close(release)
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(proxy.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := make([]byte, len("data: ready\n\n"))
	if _, err := io.ReadFull(resp.Body, buf); err != nil || string(buf) != "data: ready\n\n" {
		t.Fatalf("stream first frame %q, error %v", buf, err)
	}
}
