package memories

// A local stand-in for Hindsight's conversation endpoints. Tests assert
// on the exact JSON sent (retain payloads, update_mode, operation ids)
// and script the responses they need (recall facts per bank, reflect
// answers, operation status sequences). It lives only in tests.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type fakeRequest struct {
	Method string
	Path   string
	Body   string
	Header http.Header
}

type fakeOp struct {
	Bank   string
	Status string
}

type fakeHindsight struct {
	srv *httptest.Server

	mu       sync.Mutex
	banks    map[string]string // bank id → retain_mission
	ops      map[string]*fakeOp
	opOwner  map[string]string // op id → bank id
	requests []fakeRequest
	nextOp   int

	recallByBank   map[string][]map[string]any
	recallFail     map[string]int
	recallHang     bool
	bankHang       map[string]bool
	recallSeen     chan string
	bankCreates    map[string]int
	bankCreateFail map[string]int

	reflectText  string
	reflectFacts []map[string]any

	opStatus    string // overrides every op's stored status when set
	opMissing   bool   // 404, the legacy absent-operation answer
	opNotFound  bool   // 200 with status "not_found", the pinned server's answer
	failPollFor string // one status lookup for this operation answers 503
	retries     int
	// Retry answers, for the closed-operation paths.
	retryRefuse  bool // 409: Hindsight will not run this operation again
	retryMissing bool // 404: the operation record is gone

	loseAckNext  bool // accept the operation, then answer 500 (lost ack)
	conflictNext bool // answer 409 once
	submitFail   int  // upcoming retains to reject before working
	submitStatus int  // the rejection status (default 503)
}

func newFakeHindsight(t *testing.T) *fakeHindsight {
	t.Helper()
	f := &fakeHindsight{
		banks:          map[string]string{},
		ops:            map[string]*fakeOp{},
		opOwner:        map[string]string{},
		recallByBank:   map[string][]map[string]any{},
		recallFail:     map[string]int{},
		recallSeen:     make(chan string, 16),
		bankCreates:    map[string]int{},
		bankCreateFail: map[string]int{},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeHindsight) url() string { return f.srv.URL }

func (f *fakeHindsight) requestsLog() []fakeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]fakeRequest, len(f.requests))
	copy(out, f.requests)
	return out
}

// retainBodies returns the decoded retain bodies, in arrival order.
func (f *fakeHindsight) retainBodies(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, r := range f.requestsLog() {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.Path, "/memories") {
			continue
		}
		var body map[string]any
		if err := json.Unmarshal([]byte(r.Body), &body); err != nil {
			t.Fatalf("decode retain body: %v", err)
		}
		out = append(out, body)
	}
	return out
}

func (f *fakeHindsight) bankCreatesCount() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]int, len(f.bankCreates))
	for k, v := range f.bankCreates {
		out[k] = v
	}
	return out
}

func (f *fakeHindsight) createdBanks() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]string, len(f.banks))
	for k, v := range f.banks {
		out[k] = v
	}
	return out
}

func (f *fakeHindsight) setOpStatus(bank, opID, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if op, ok := f.ops[opID]; ok {
		op.Status = status
	} else {
		f.ops[opID] = &fakeOp{Bank: bank, Status: status}
		f.opOwner[opID] = bank
	}
}

func (f *fakeHindsight) retryCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.retries
}

func (f *fakeHindsight) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.requests = append(f.requests, fakeRequest{Method: r.Method, Path: r.URL.Path, Body: string(body), Header: r.Header.Clone()})
	f.mu.Unlock()

	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	// v1/default/banks/{bank}[/...]
	if len(parts) < 4 || parts[0] != "v1" || parts[1] != "default" || parts[2] != "banks" {
		http.NotFound(w, r)
		return
	}
	bank := parts[3]
	rest := parts[4:]

	switch {
	case (r.Method == http.MethodPost || r.Method == http.MethodPut) && len(rest) == 0:
		f.createBank(w, r, bank, body)
	case r.Method == http.MethodPost && len(rest) == 1 && rest[0] == "memories":
		f.retain(w, bank, body)
	case r.Method == http.MethodPost && len(rest) == 2 && rest[0] == "memories" && rest[1] == "recall":
		f.recall(w, r, bank)
	case r.Method == http.MethodPost && len(rest) == 1 && rest[0] == "reflect":
		f.reflect(w, r, bank)
	case r.Method == http.MethodGet && len(rest) == 2 && rest[0] == "operations":
		f.operationStatus(w, bank, rest[1])
	case r.Method == http.MethodPost && len(rest) == 3 && rest[0] == "operations" && rest[2] == "retry":
		f.retryOperation(w, bank, rest[1])
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeHindsight) createBank(w http.ResponseWriter, r *http.Request, bank string, body []byte) {
	var req struct {
		RetainMission string `json:"retain_mission"`
	}
	_ = json.Unmarshal(body, &req)
	f.mu.Lock()
	if status := f.bankCreateFail[bank]; status != 0 {
		f.mu.Unlock()
		http.Error(w, "injected bank create failure", status)
		return
	}
	f.bankCreates[bank]++
	hang := f.bankHang[bank]
	if !hang {
		f.banks[bank] = req.RetainMission
	}
	f.mu.Unlock()
	if hang {
		<-r.Context().Done()
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"bank_id": bank, "name": bank, "mission": "",
		"disposition": map[string]any{"skepticism": 3, "literalism": 3, "empathy": 3},
	})
}

func (f *fakeHindsight) retain(w http.ResponseWriter, bank string, body []byte) {
	var req struct {
		Async       *bool  `json:"async"`
		OperationID string `json:"operation_id"`
		Items       []struct {
			Content    json.RawMessage   `json:"content"`
			DocumentID string            `json:"document_id"`
			UpdateMode string            `json:"update_mode"`
			Context    string            `json:"context"`
			Timestamp  string            `json:"timestamp"`
			Metadata   map[string]string `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if f.submitFail > 0 {
		f.submitFail--
		status := f.submitStatus
		if status == 0 {
			status = http.StatusServiceUnavailable
		}
		http.Error(w, "injected retain failure", status)
		return
	}

	opID := req.OperationID
	if opID == "" {
		f.nextOp++
		opID = "fake-op-" + itoa(f.nextOp)
	}
	if f.conflictNext {
		f.conflictNext = false
		http.Error(w, "operation id conflict", http.StatusConflict)
		return
	}
	if owner, ok := f.opOwner[opID]; ok {
		if owner != bank {
			http.Error(w, "operation id belongs to another bank", http.StatusConflict)
			return
		}
		// A repeat of the same id is the original operation; no new work.
		writeJSON(w, http.StatusOK, map[string]any{
			"success": true, "bank_id": bank, "items_count": len(req.Items),
			"async": true, "operation_id": opID,
		})
		return
	}
	if _, ok := f.banks[bank]; !ok {
		f.banks[bank] = ""
	}
	f.ops[opID] = &fakeOp{Bank: bank, Status: "pending"}
	f.opOwner[opID] = bank
	if f.loseAckNext {
		f.loseAckNext = false
		http.Error(w, "acknowledgement lost", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true, "bank_id": bank, "items_count": len(req.Items),
		"async": req.Async == nil || *req.Async, "operation_id": opID,
	})
}

func (f *fakeHindsight) recall(w http.ResponseWriter, r *http.Request, bank string) {
	f.mu.Lock()
	created := f.banks[bank]
	_, known := f.banks[bank]
	fail := f.recallFail[bank]
	hang := f.recallHang
	results := f.recallByBank[bank]
	f.mu.Unlock()

	_ = created
	if !known {
		http.Error(w, "bank not found", http.StatusNotFound)
		return
	}
	select {
	case f.recallSeen <- bank:
	default:
	}
	if fail != 0 {
		http.Error(w, "scripted failure", fail)
		return
	}
	if hang {
		<-r.Context().Done()
		return
	}
	if results == nil {
		results = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

func (f *fakeHindsight) reflect(w http.ResponseWriter, r *http.Request, bank string) {
	f.mu.Lock()
	_, known := f.banks[bank]
	text := f.reflectText
	facts := f.reflectFacts
	f.mu.Unlock()

	if !known {
		http.Error(w, "bank not found", http.StatusNotFound)
		return
	}
	select {
	case f.recallSeen <- bank:
	default:
	}
	resp := map[string]any{"text": text}
	if facts != nil {
		resp["based_on"] = map[string]any{"memories": facts}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (f *fakeHindsight) operationStatus(w http.ResponseWriter, bank, opID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failPollFor == opID {
		f.failPollFor = ""
		http.Error(w, "injected status failure", http.StatusServiceUnavailable)
		return
	}
	if f.opMissing {
		http.NotFound(w, nil)
		return
	}
	if f.opNotFound {
		writeJSON(w, http.StatusOK, map[string]any{"operation_id": opID, "status": "not_found"})
		return
	}
	op, ok := f.ops[opID]
	if !ok {
		http.NotFound(w, nil)
		return
	}
	status := op.Status
	if f.opStatus != "" {
		status = f.opStatus
	}
	writeJSON(w, http.StatusOK, map[string]any{"operation_id": opID, "status": status})
}

func (f *fakeHindsight) retryOperation(w http.ResponseWriter, bank, opID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retries++
	if f.retryRefuse {
		http.Error(w, "operation cannot be retried", http.StatusConflict)
		return
	}
	if f.retryMissing {
		http.NotFound(w, nil)
		return
	}
	if op, ok := f.ops[opID]; ok {
		op.Status = "pending"
	} else {
		f.ops[opID] = &fakeOp{Bank: bank, Status: "pending"}
		f.opOwner[opID] = bank
	}
	// The real endpoint answers RetryOperationResponse, whose `success`
	// field the SDK requires before it reports the retry accepted.
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true, "message": "Operation queued for retry", "operation_id": opID,
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
