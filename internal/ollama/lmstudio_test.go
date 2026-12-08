package ollama

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/keneo/docker-dynamic-limits/internal/events"
	"github.com/keneo/docker-dynamic-limits/internal/model"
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

func TestSharedBidAcrossProviders(t *testing.T) {
	ms := testutil.NewMockStore()
	mp := testutil.NewMockProxy()
	bus := events.NewBus()
	book := NewBidBook(ms, 0)
	oq := NewQueue(Config{OllamaURL: "http://127.0.0.1:11434", Bids: book}, mp, ms, bus)
	defer oq.Stop()
	lq := NewQueue(Config{Provider: ProviderLMStudio, OllamaURL: "http://127.0.0.1:1234", Bids: book}, mp, ms, bus)
	defer lq.Stop()
	sub := bus.Subscribe(events.Filter{})
	defer bus.Unsubscribe(sub)

	lq.SetBid("c1", 42)
	if oq.GetBid("c1") != 42 || lq.GetBid("c1") != 42 {
		t.Errorf("bids: ollama %d, lmstudio %d; want 42 for both", oq.GetBid("c1"), lq.GetBid("c1"))
	}
	for _, k := range []model.LimitType{BidUsageKey, "ollama-bid", "lmstudio-bid"} {
		if v, _ := ms.GetUsage("c1", k); v != 42 {
			t.Errorf("persisted %s = %d, want 42", k, v)
		}
	}
	got := map[events.EventType]bool{}
	for i := 0; i < 2; i++ {
		select {
		case e := <-sub.C:
			got[e.Type] = true
		case <-time.After(time.Second):
		}
	}
	if !got[events.OllamaBidChange] || !got[events.LMStudioBidChange] {
		t.Errorf("bid change events = %v, want both providers", got)
	}

	oq.SetDefaultBid(7)
	if lq.GetConfig().DefaultBid != 7 || book.Effective("c2") != 7 || book.Effective("c1") != 42 {
		t.Errorf("default bid not shared: lmstudio %d, effective c2 %d", lq.GetConfig().DefaultBid, book.Effective("c2"))
	}

	// Restore from the store into a fresh book.
	book2 := NewBidBook(ms, 0)
	book2.Restore([]string{"c1"})
	if book2.Get("c1") != 42 {
		t.Errorf("restored bid = %d, want 42", book2.Get("c1"))
	}

	oq.RemoveContainer("c1")
	if lq.GetBid("c1") != 0 {
		t.Error("removing a container must drop its shared bid")
	}
}

func TestBidRestoreFromLegacyKeys(t *testing.T) {
	ms := testutil.NewMockStore()
	ms.SetUsage("c1", "ollama-bid", 10)
	ms.SetUsage("c1", "lmstudio-bid", 40)
	book := NewBidBook(ms, 0)
	book.Restore([]string{"c1", "c2"})
	if book.Get("c1") != 40 {
		t.Errorf("bid = %d, want 40 (highest legacy bid)", book.Get("c1"))
	}
	if book.Get("c2") != 0 {
		t.Errorf("c2 bid = %d, want 0", book.Get("c2"))
	}
}

func TestQueueTimeoutDoesNotAbortStartedRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		io.WriteString(w, `{"usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	defer srv.Close()
	q, mp, _, _ := newTestLMStudioQueue(srv.URL)
	defer q.Stop()
	q.SetBid("c1", 1000)

	w := lmRequest(q, "c1", "/v1/messages", map[string]interface{}{"model": "shell4b", "queue_timeout": 0.1}, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (queue_timeout applies only before the request starts); body %s", w.Code, w.Body.String())
	}
	if mp.GetSpending("c1") <= 0 {
		t.Error("completed request should be billed")
	}
}

func TestClientDisconnect(t *testing.T) {
	var mu sync.Mutex
	var upstream []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]interface{}
		json.Unmarshal(b, &body)
		mu.Lock()
		upstream = append(upstream, fmt.Sprint(body["max_tokens"]))
		mu.Unlock()
		select {
		case <-time.After(400 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		io.WriteString(w, `{}`)
	}))
	defer srv.Close()
	q, mp, _, _ := newTestLMStudioQueue(srv.URL)
	defer q.Stop()
	q.SetBid("active", 1000)
	q.SetBid("pending", 1000)

	send := func(containerID string, tag int, after time.Duration) chan int {
		done := make(chan int, 1)
		go func() {
			data, _ := json.Marshal(map[string]interface{}{"model": "shell4b", "max_tokens": tag})
			ctx, cancel := context.WithTimeout(context.Background(), after)
			defer cancel()
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(data)).WithContext(ctx)
			w := httptest.NewRecorder()
			q.HandleRequest(containerID, w, req)
			done <- w.Code
		}()
		return done
	}

	// "active" starts at once and disconnects after 100 ms; "pending" waits
	// behind it and disconnects after 50 ms, before its turn.
	a := send("active", 1, 100*time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	p := send("pending", 2, 50*time.Millisecond)
	<-a
	<-p
	time.Sleep(200 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(upstream) != 1 || upstream[0] != "1" {
		t.Errorf("upstream requests = %v, want only the active one", upstream)
	}
	if s := mp.GetSpending("active"); s != 0 {
		t.Errorf("aborted active request billed %d, want 0", s)
	}
	if s := mp.GetSpending("pending"); s != 0 {
		t.Errorf("dropped pending request billed %d, want 0", s)
	}
	if st := q.QueueStatus(); st.Active != nil || st.Size != 0 {
		t.Errorf("queue not empty after disconnects: %+v", st)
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

// sharedFixture holds an Ollama and an LM Studio queue on one scheduler and
// bid book, each backed by a mock server that records the order of requests
// and the highest number of requests running at once across both.
type sharedFixture struct {
	oq, lq  *Queue
	sched   *Scheduler
	mp      *testutil.MockProxy
	bus     *events.Bus
	mu      sync.Mutex
	order   []string
	running int
	maxConc int
	close   func()
}

func newSharedFixture(t *testing.T, delay time.Duration) *sharedFixture {
	f := &sharedFixture{mp: testutil.NewMockProxy(), bus: events.NewBus()}
	handler := func(provider string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			var body map[string]interface{}
			json.Unmarshal(b, &body)
			f.mu.Lock()
			f.order = append(f.order, fmt.Sprintf("%s:%v", provider, body["tag"]))
			f.running++
			if f.running > f.maxConc {
				f.maxConc = f.running
			}
			f.mu.Unlock()
			defer func() { f.mu.Lock(); f.running--; f.mu.Unlock() }()
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
			io.WriteString(w, `{"done":true}`)
		}
	}
	os := httptest.NewServer(handler("ollama"))
	ls := httptest.NewServer(handler("lmstudio"))
	ms := testutil.NewMockStore()
	book := NewBidBook(ms, 0)
	f.sched = NewScheduler(10)
	f.oq = NewQueue(Config{OllamaURL: os.URL, Bids: book, Scheduler: f.sched, RequestTimeout: 5 * time.Second}, f.mp, ms, f.bus)
	f.lq = NewQueue(Config{Provider: ProviderLMStudio, OllamaURL: ls.URL, Bids: book, Scheduler: f.sched, RequestTimeout: 5 * time.Second}, f.mp, ms, f.bus)
	f.close = func() {
		f.oq.Stop()
		f.lq.Stop()
		f.sched.Stop()
		os.Close()
		ls.Close()
	}
	return f
}

// send issues a request through q in the background; the client gives up
// after `after` (0 = never).
func (f *sharedFixture) send(q *Queue, containerID string, tag int, after time.Duration) chan int {
	path := "/api/chat"
	if q == f.lq {
		path = "/v1/messages"
	}
	done := make(chan int, 1)
	go func() {
		data, _ := json.Marshal(map[string]interface{}{"model": "m", "tag": tag})
		ctx := context.Background()
		if after > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, after)
			defer cancel()
		}
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(data)).WithContext(ctx)
		w := httptest.NewRecorder()
		q.HandleRequest(containerID, w, req)
		done <- w.Code
	}()
	return done
}

func TestSharedSchedulerOneAtATimeByBid(t *testing.T) {
	f := newSharedFixture(t, 150*time.Millisecond)
	defer f.close()
	f.oq.SetBid("low", 10)
	f.lq.SetBid("high", 900)
	f.oq.SetBid("first", 1)

	first := f.send(f.oq, "first", 1, 0)
	time.Sleep(30 * time.Millisecond) // "first" is running on Ollama
	low := f.send(f.oq, "low", 2, 0)
	time.Sleep(10 * time.Millisecond)
	high := f.send(f.lq, "high", 3, 0)
	time.Sleep(10 * time.Millisecond)

	st := f.oq.QueueStatus()
	if st.Active == nil || st.Active.ContainerID != "first" || st.Active.Provider != "ollama" {
		t.Fatalf("active = %+v, want first on ollama", st.Active)
	}
	if len(st.Pending) != 2 || st.Pending[0].ContainerID != "high" || st.Pending[0].Provider != "lmstudio" ||
		st.Pending[1].ContainerID != "low" || st.Pending[1].Provider != "ollama" {
		t.Fatalf("pending = %+v, want high (lmstudio) then low (ollama)", st.Pending)
	}
	if lst := f.lq.QueueStatus(); len(lst.Pending) != 2 || lst.Active == nil {
		t.Errorf("LM Studio queue status must show the whole shared queue, got %+v", lst)
	}

	for _, c := range []chan int{first, low, high} {
		if code := <-c; code != http.StatusOK {
			t.Errorf("status = %d, want 200", code)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.maxConc != 1 {
		t.Errorf("max concurrent upstream requests = %d, want 1", f.maxConc)
	}
	want := []string{"ollama:1", "lmstudio:3", "ollama:2"}
	if fmt.Sprint(f.order) != fmt.Sprint(want) {
		t.Errorf("order = %v, want %v", f.order, want)
	}
}

func TestSharedSchedulerOneRequestPerContainer(t *testing.T) {
	f := newSharedFixture(t, 200*time.Millisecond)
	defer f.close()

	a := f.send(f.oq, "c1", 1, 0)
	time.Sleep(30 * time.Millisecond)
	// Active on Ollama → LM Studio refused.
	if code := <-f.send(f.lq, "c1", 2, 0); code != http.StatusConflict {
		t.Errorf("second provider while active: status %d, want 409", code)
	}
	// Pending on LM Studio → Ollama refused.
	p := f.send(f.lq, "c2", 3, 0)
	time.Sleep(20 * time.Millisecond)
	if code := <-f.send(f.oq, "c2", 4, 0); code != http.StatusConflict {
		t.Errorf("second provider while pending: status %d, want 409", code)
	}
	<-a
	<-p
}

func TestSharedSchedulerCancel(t *testing.T) {
	f := newSharedFixture(t, 300*time.Millisecond)
	defer f.close()

	a := f.send(f.oq, "busy", 1, 0)
	time.Sleep(30 * time.Millisecond)
	p := f.send(f.lq, "c1", 2, 0)
	time.Sleep(20 * time.Millisecond)

	// DELETE /ollama/queue cancels only Ollama requests.
	if f.oq.CancelEntry("c1") {
		t.Error("Ollama CancelEntry cancelled an LM Studio request")
	}
	// DELETE /inference/queue cancels whatever provider.
	if !f.sched.CancelEntry("c1") {
		t.Error("Scheduler.CancelEntry did not cancel the LM Studio request")
	}
	if code := <-p; code != http.StatusBadGateway {
		t.Errorf("cancelled request status = %d, want 502", code)
	}
	<-a
}

// A client that disconnects while its request runs frees its slot at once:
// its next request, to either provider, is not refused with 409.
func TestSharedSchedulerDisconnectFreesContainer(t *testing.T) {
	f := newSharedFixture(t, 2*time.Second)
	defer f.close()

	<-f.send(f.lq, "c1", 1, 100*time.Millisecond) // gives up while running
	time.Sleep(50 * time.Millisecond)
	if st := f.sched.Status(); st.Active != nil || len(st.Pending) != 0 {
		t.Fatalf("queue after disconnect = %+v, want empty", st)
	}
	again := f.send(f.oq, "c1", 2, 100*time.Millisecond)
	if code := <-again; code == http.StatusConflict {
		t.Error("request after disconnect refused with 409")
	}
	if s := f.mp.GetSpending("c1"); s != 0 {
		t.Errorf("aborted requests billed %d, want 0", s)
	}
}
