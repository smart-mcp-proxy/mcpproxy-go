package mcplogin

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

type remoteClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *remoteClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *remoteClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newRemoteStoreForTest() (*RemoteStore, *remoteClock) {
	clk := &remoteClock{t: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)}
	return NewRemoteStore([]byte("0123456789abcdef0123456789abcdef"), clk.now), clk
}

func remoteReq(client string) RemoteRequest {
	return RemoteRequest{
		RegistrationID: "reg1", ClientID: client, RedirectURI: "https://chatgpt.com/connector_platform_oauth_redirect",
		State: "st", CodeChallenge: strings.Repeat("a", 43), Resource: "https://mcp.example.com/mcp/oauth/" + client,
		Issuer: "https://mcp.example.com",
	}
}

func TestRemoteStoreCreateCaps(t *testing.T) {
	s, _ := newRemoteStoreForTest()
	for i := range 2 {
		if _, _, err := s.Create(remoteReq("a")); err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	if _, _, err := s.Create(remoteReq("a")); !errors.Is(err, ErrTooManyPendingForClient) {
		t.Fatalf("third for one client: %v", err)
	}
	for i := range 3 {
		if _, _, err := s.Create(remoteReq("c" + string(rune('0'+i)))); err != nil {
			t.Fatalf("create other %d: %v", i, err)
		}
	}
	if _, _, err := s.Create(remoteReq("z")); !errors.Is(err, ErrTooManyPending) {
		t.Fatalf("sixth in total: %v", err)
	}
}

func TestRemoteStoreUserCodesUniqueAmongPending(t *testing.T) {
	s, _ := newRemoteStoreForTest()
	seq := []string{"AAAAAAAA", "AAAAAAAA", "BBBBBBBB"}
	s.newUserCode = func() (string, error) { c := seq[0]; seq = seq[1:]; return c, nil }
	r1, _, _ := s.Create(remoteReq("a"))
	r2, _, _ := s.Create(remoteReq("b"))
	if r1.UserCode == r2.UserCode {
		t.Fatalf("duplicate user code %s", r1.UserCode)
	}
}

func TestRemoteStoreApproveDeliverConsume(t *testing.T) {
	s, clk := newRemoteStoreForTest()
	req, cookie, err := s.Create(remoteReq("a"))
	if err != nil {
		t.Fatal(err)
	}
	// Pending: the page shows status, no code.
	d, err := s.Deliver(req.Handle, cookie)
	if err != nil || d.Status != StatusPending || d.Code != "" {
		t.Fatalf("pending delivery: %+v %v", d, err)
	}
	if err := s.Approve(req.Handle, FormatUserCode(req.UserCode), RemoteDecision{Profile: "p"}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	// Without the binding cookie: status only, never the code.
	d, err = s.Deliver(req.Handle, "wrong-cookie")
	if err != nil || d.Bound || d.Code != "" {
		t.Fatalf("unbound delivery leaked: %+v %v", d, err)
	}
	d, err = s.Deliver(req.Handle, cookie)
	if err != nil || !d.Bound || d.Status != StatusApproved || !strings.HasPrefix(d.Code, RemoteCodePrefix) {
		t.Fatalf("bound delivery: %+v %v", d, err)
	}
	code := d.Code
	// Delivered once only.
	if d2, _ := s.Deliver(req.Handle, cookie); d2.Code != "" {
		t.Fatal("code delivered twice")
	}
	clk.add(10 * time.Second)
	gen := s.Generation()
	// A refused precheck (the client paused) leaves the code usable.
	paused := errors.New("paused")
	if _, err := s.ConsumeChecked(code, gen, func(RemoteRequest) error { return paused }, func(RemoteRequest) error {
		t.Fatal("commit after a refused precheck")
		return nil
	}); !errors.Is(err, paused) {
		t.Fatalf("precheck: %v", err)
	}
	got, err := s.Consume(code, gen, func(r RemoteRequest) error {
		if r.Decision.Profile != "p" {
			t.Fatalf("decision lost: %+v", r.Decision)
		}
		return nil
	})
	if err != nil || got.Handle != req.Handle {
		t.Fatalf("consume: %v", err)
	}
	if _, err := s.Consume(code, gen, func(RemoteRequest) error { return nil }); !errors.Is(err, ErrCodeReused) {
		t.Fatalf("second consume: %v", err)
	}
}

func TestRemoteStoreCodeExpiresAfterDelivery(t *testing.T) {
	s, clk := newRemoteStoreForTest()
	req, cookie, _ := s.Create(remoteReq("a"))
	_ = s.Approve(req.Handle, req.UserCode, RemoteDecision{})
	d, _ := s.Deliver(req.Handle, cookie)
	clk.add(CodeLifetime + time.Second)
	if _, err := s.Consume(d.Code, s.Generation(), func(RemoteRequest) error { return nil }); !errors.Is(err, ErrCodeUnknown) {
		t.Fatalf("expired code: %v", err)
	}
}

func TestRemoteStoreUndeliveredCodeUnusable(t *testing.T) {
	s, _ := newRemoteStoreForTest()
	req, _, _ := s.Create(remoteReq("a"))
	_ = s.Approve(req.Handle, req.UserCode, RemoteDecision{})
	// Peek the code without delivering it (white box): the store refuses it.
	s.mu.Lock()
	code := s.reqs[req.Handle].code
	s.mu.Unlock()
	if _, err := s.Consume(code, s.Generation(), func(RemoteRequest) error { return nil }); !errors.Is(err, ErrCodeUnknown) {
		t.Fatalf("undelivered code consumed: %v", err)
	}
}

func TestRemoteStoreGenerationFencesCodes(t *testing.T) {
	s, _ := newRemoteStoreForTest()
	req, cookie, _ := s.Create(remoteReq("a"))
	_ = s.Approve(req.Handle, req.UserCode, RemoteDecision{})
	d, _ := s.Deliver(req.Handle, cookie)
	old := s.Generation()
	s.CancelAll()
	if s.Generation() == old {
		t.Fatal("CancelAll did not advance the generation")
	}
	if _, err := s.Consume(d.Code, s.Generation(), func(RemoteRequest) error { return nil }); err == nil {
		t.Fatal("code survived CancelAll")
	}
	// A caller holding the old generation is refused too.
	if _, err := s.Consume(d.Code, old, func(RemoteRequest) error { return nil }); err == nil {
		t.Fatal("old-generation exchange succeeded")
	}
}

func TestRemoteStoreWrongCodes(t *testing.T) {
	s, _ := newRemoteStoreForTest()
	a, cookieA, _ := s.Create(remoteReq("a"))
	b, _, _ := s.Create(remoteReq("b"))
	wrong := "ZZZZZZZZ"
	if wrong == a.UserCode || wrong == b.UserCode {
		wrong = "YYYYYYYY"
	}
	// The same wrong code for the same request counts once.
	for range 3 {
		if err := s.Approve(a.Handle, wrong, RemoteDecision{}); !errors.Is(err, ErrWrongUserCode) {
			t.Fatalf("wrong code: %v", err)
		}
	}
	if n := s.WrongCodeCount(); n != 1 {
		t.Fatalf("strikes = %d, want 1", n)
	}
	// A code that matches another request is wrong for this one.
	if err := s.Approve(a.Handle, b.UserCode, RemoteDecision{}); !errors.Is(err, ErrWrongUserCode) {
		t.Fatalf("cross-request code: %v", err)
	}
	for i, c := range []string{"QQQQQQQQ", "RRRRRRRR"} {
		if err := s.Approve(a.Handle, c, RemoteDecision{}); !errors.Is(err, ErrWrongUserCode) {
			t.Fatalf("wrong %d: %v", i, err)
		}
	}
	// Fifth distinct wrong code: every pending request is cancelled.
	if _, err := s.FindByCode("SSSSSSSS"); !errors.Is(err, ErrTooManyWrongCodes) {
		t.Fatalf("fifth strike: %v", err)
	}
	for _, h := range []string{a.Handle, b.Handle} {
		r, ok := s.Get(h)
		if !ok || r.Status != StatusCancelled {
			t.Fatalf("request %s not cancelled: %+v", h, r)
		}
	}
	// The waiting browser of a cancelled request is sent access_denied.
	d, err := s.Deliver(a.Handle, cookieA)
	if err != nil || d.Status != StatusCancelled || !d.Bound {
		t.Fatalf("cancelled delivery: %+v %v", d, err)
	}
	// Even the right code no longer approves.
	if err := s.Approve(a.Handle, a.UserCode, RemoteDecision{}); err == nil {
		t.Fatal("cancelled request approved")
	}
}

func TestRemoteStoreFindByCode(t *testing.T) {
	s, _ := newRemoteStoreForTest()
	a, _, _ := s.Create(remoteReq("a"))
	h, err := s.FindByCode(strings.ToLower(FormatUserCode(a.UserCode)))
	if err != nil || h != a.Handle {
		t.Fatalf("find: %q %v", h, err)
	}
	if _, err := s.FindByCode("not-a-code"); !errors.Is(err, ErrWrongUserCode) {
		t.Fatalf("malformed: %v", err)
	}
}

func TestRemoteStoreDecidedKeptForGraceThenUnknown(t *testing.T) {
	s, clk := newRemoteStoreForTest()
	req, cookie, _ := s.Create(remoteReq("a"))
	if err := s.Deny(req.Handle); err != nil {
		t.Fatal(err)
	}
	clk.add(9 * time.Minute)
	if d, err := s.Deliver(req.Handle, cookie); err != nil || d.Status != StatusDenied {
		t.Fatalf("denied delivery inside grace: %+v %v", d, err)
	}
	clk.add(2 * time.Minute)
	if _, err := s.Deliver(req.Handle, cookie); !errors.Is(err, ErrRequestNotFound) {
		t.Fatalf("after grace: %v", err)
	}
}

func TestRemoteStoreExpiry(t *testing.T) {
	s, clk := newRemoteStoreForTest()
	req, cookie, _ := s.Create(remoteReq("a"))
	clk.add(RequestLifetime + time.Second)
	d, err := s.Deliver(req.Handle, cookie)
	if err != nil || d.Status != StatusExpired {
		t.Fatalf("expired: %+v %v", d, err)
	}
	if err := s.Approve(req.Handle, req.UserCode, RemoteDecision{}); err == nil {
		t.Fatal("expired request approved")
	}
	// An expired request no longer counts against the caps.
	for range 2 {
		if _, _, err := s.Create(remoteReq("a")); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRemoteStoreCancelWhere(t *testing.T) {
	s, _ := newRemoteStoreForTest()
	a, _, _ := s.Create(remoteReq("a"))
	b, _, _ := s.Create(remoteReq("b"))
	n := s.CancelWhere(func(r RemoteRequest) bool { return r.ClientID == "a" })
	if n != 1 {
		t.Fatalf("cancelled %d", n)
	}
	if r, _ := s.Get(a.Handle); r.Status != StatusCancelled {
		t.Fatal("a not cancelled")
	}
	if r, _ := s.Get(b.Handle); r.Status != StatusPending {
		t.Fatal("b cancelled")
	}
}

func TestRemoteStoreConcurrentApproveOneWins(t *testing.T) {
	s, _ := newRemoteStoreForTest()
	req, _, _ := s.Create(remoteReq("a"))
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Approve(req.Handle, req.UserCode, RemoteDecision{}); err == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("%d approvals succeeded", wins)
	}
}
