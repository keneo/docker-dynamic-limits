package ollama

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/keneo/docker-dynamic-limits/internal/events"
	"github.com/keneo/docker-dynamic-limits/internal/testutil"
)

func newTestLMStudioQueue(url string) (*Queue, *testutil.MockProxy, *testutil.MockStore, *events.Bus) {
	mp := testutil.NewMockProxy()
	ms := testutil.NewMockStore()
	bus := events.NewBus()
	q := NewQueue(Config{
		Provider:       ProviderLMStudio,
		OllamaURL:      url,
		AllowedModels:  []string{"shell4b"},
		MaxQueueSize:   5,
		RequestTimeout: 10 * time.Second,
	}, mp, ms, bus)
	return q, mp, ms, bus
}

func lmRequest(q *Queue, containerID, path string, body map[string]interface{}, hdr map[string]string) *httptest.ResponseRecorder {
	data, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(data))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	q.HandleRequest(containerID, w, req)
	return w
}

func TestZeroProviderIsOllama(t *testing.T) {
	q, _, _, _ := newTestQueue("http://127.0.0.1:11434")
	defer q.Stop()
	if q.Name() != "ollama" {
		t.Errorf("Name() = %q, want ollama", q.Name())
	}
}

func TestLMStudioAnthropicMessages(t *testing.T) {
	var gotPath, gotVersion, gotBeta string
	var gotBody map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotVersion = r.Header.Get("Anthropic-Version")
		gotBeta = r.Header.Get("Anthropic-Beta")
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &gotBody)
		time.Sleep(50 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"type":"message","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":12,"output_tokens":3}}`)
	}))
	defer srv.Close()

	q, mp, _, bus := newTestLMStudioQueue(srv.URL)
	defer q.Stop()
	sub := bus.Subscribe(events.Filter{Types: []events.EventType{events.LMStudioDequeue}})
	defer bus.Unsubscribe(sub)

	q.SetBid("c1", 1000)
	w := lmRequest(q, "c1", "/v1/messages", map[string]interface{}{
		"model":         "shell4b",
		"max_tokens":    16,
		"messages":      []map[string]string{{"role": "user", "content": "Hello"}},
		"queue_timeout": 30,
	}, map[string]string{"Anthropic-Version": "2023-06-01", "Anthropic-Beta": "x", "X-Api-Key": "secret"})

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	if gotPath != "/v1/messages" {
		t.Errorf("upstream path = %q", gotPath)
	}
	if gotVersion != "2023-06-01" || gotBeta != "x" {
		t.Errorf("forwarded headers: version=%q beta=%q", gotVersion, gotBeta)
	}
	if _, ok := gotBody["queue_timeout"]; ok {
		t.Error("queue_timeout must be stripped before forwarding")
	}
	if mp.GetSpending("c1") <= 0 {
		t.Errorf("spending = %d, want > 0 (wall seconds × bid)", mp.GetSpending("c1"))
	}

	select {
	case e := <-sub.C:
		var d events.OllamaDequeueData
		json.Unmarshal(e.Data, &d)
		if d.Model != "shell4b" || d.InputTokens != 12 || d.OutputTokens != 3 || d.Cost <= 0 {
			t.Errorf("dequeue data = %+v", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no lmstudio_dequeue event")
	}
}

func TestLMStudioOpenAIChat(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "" || r.Header.Get("Authorization") != "" {
			t.Errorf("credentials must not be forwarded")
		}
		io.WriteString(w, `{"choices":[{"message":{"content":"hi"}}],"usage":{"prompt_tokens":7,"completion_tokens":2}}`)
	}))
	defer srv.Close()

	q, _, _, _ := newTestLMStudioQueue(srv.URL)
	defer q.Stop()
	w := lmRequest(q, "c1", "/v1/chat/completions", map[string]interface{}{
		"model":    "shell4b",
		"messages": []map[string]string{{"role": "user", "content": "Hello"}},
	}, map[string]string{"Authorization": "Bearer x"})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
}

func TestLMStudioUnknownPath(t *testing.T) {
	q, _, _, _ := newTestLMStudioQueue("http://127.0.0.1:1234")
	defer q.Stop()
	for _, p := range []string{"/api/chat", "/v1/models", "/v1/embeddings"} {
		w := lmRequest(q, "c1", p, map[string]interface{}{"model": "shell4b"}, nil)
		if w.Code != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404", p, w.Code)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/messages", nil)
	w := httptest.NewRecorder()
	q.HandleRequest("c1", w, req)
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: status = %d, want 405", w.Code)
	}
}

func TestLMStudioModelAndBudget(t *testing.T) {
	q, mp, ms, _ := newTestLMStudioQueue("http://127.0.0.1:1234")
	defer q.Stop()

	w := lmRequest(q, "c1", "/v1/messages", map[string]interface{}{"model": "other"}, nil)
	if w.Code != http.StatusBadRequest {
		t.Errorf("unknown model: status = %d, want 400", w.Code)
	}

	ms.SetLimit("c1", "spending", 100)
	mp.AddSpending("c1", 100)
	w = lmRequest(q, "c1", "/v1/messages", map[string]interface{}{"model": "shell4b"}, nil)
	if w.Code != http.StatusPaymentRequired {
		t.Errorf("budget exceeded: status = %d, want 402", w.Code)
	}
}

func TestLMStudioBidPersistence(t *testing.T) {
	q, _, ms, bus := newTestLMStudioQueue("http://127.0.0.1:1234")
	defer q.Stop()
	sub := bus.Subscribe(events.Filter{})
	defer bus.Unsubscribe(sub)

	q.SetBid("c1", 42)
	if v, _ := ms.GetUsage("c1", "lmstudio-bid"); v != 42 {
		t.Errorf("lmstudio-bid usage = %d, want 42", v)
	}
	if v, _ := ms.GetUsage("c1", "ollama-bid"); v != 0 {
		t.Errorf("ollama-bid must not be touched, got %d", v)
	}
	select {
	case e := <-sub.C:
		if e.Type != events.LMStudioBidChange {
			t.Errorf("event type = %s, want lmstudio_bid_change", e.Type)
		}
	case <-time.After(time.Second):
		t.Fatal("no bid change event")
	}

	q2, _, _, _ := newTestLMStudioQueue("http://127.0.0.1:1234")
	defer q2.Stop()
	q2.store = ms
	q2.RestoreBids([]string{"c1"})
	if q2.GetBid("c1") != 42 {
		t.Errorf("restored bid = %d, want 42", q2.GetBid("c1"))
	}
}

func TestMatchesPorts(t *testing.T) {
	q, _, _, _ := newTestLMStudioQueue("http://host.docker.internal:1234")
	defer q.Stop()
	cases := map[string]bool{
		"host.docker.internal:1234":  true,
		"host.docker.internal":       true,
		"host.docker.internal:11434": false,
		"other:1234":                 false,
	}
	for host, want := range cases {
		if got := q.Matches(host); got != want {
			t.Errorf("Matches(%q) = %v, want %v", host, got, want)
		}
	}

	noPort, _, _, _ := newTestQueue("http://192.168.1.100")
	defer noPort.Stop()
	if !noPort.Matches("192.168.1.100:11434") {
		t.Error("URL without port should match any port")
	}
}

func TestParseTokenUsage(t *testing.T) {
	cases := []struct {
		body    string
		in, out int64
	}{
		{`{"usage":{"input_tokens":5,"output_tokens":6}}`, 5, 6},
		{`{"usage":{"prompt_tokens":7,"completion_tokens":8}}`, 7, 8},
		{`{"prompt_eval_count":9,"eval_count":10}`, 9, 10},
		{`not json`, 0, 0},
	}
	for _, c := range cases {
		in, out := parseTokenUsage([]byte(c.body))
		if in != c.in || out != c.out {
			t.Errorf("%s: got %d/%d, want %d/%d", c.body, in, out, c.in, c.out)
		}
	}
}
