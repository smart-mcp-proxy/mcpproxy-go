package mcplogin

import (
	"crypto/subtle"
	"errors"
	"sort"
	"sync"
	"time"
)

// Spec 145: the in-memory remote authorization requests (FR-014..FR-016).
// They are kept apart from the loopback Store: separate caps (FR-027), their
// own codes (mcp_rac_), a user code the administrator types on a local
// surface, a binding cookie that alone receives the code (FR-015), and a
// wrong-code counter shared by every remote request (FR-016).

// Remote limits.
const (
	// MaxPendingRemoteRequests caps pending remote requests in total.
	MaxPendingRemoteRequests = 5
	// MaxPendingRemoteRequestsPerClient caps pending remote requests per client.
	MaxPendingRemoteRequestsPerClient = 2
	// RemoteDecidedGrace keeps a decided, expired or cancelled request so the
	// waiting page can still return the browser to the client.
	RemoteDecidedGrace = 10 * time.Minute
	// RemoteWrongCodeLimit wrong codes within RemoteWrongCodeWindow cancel
	// every pending remote request.
	RemoteWrongCodeLimit  = 5
	RemoteWrongCodeWindow = 10 * time.Minute
)

// Remote store errors.
var (
	// ErrTooManyPendingForClient: the client already has its pending requests.
	ErrTooManyPendingForClient = errors.New("mcplogin: too many pending sign-in requests for this client")
	// ErrWrongUserCode: the user code matches no pending request (or not the
	// named one).
	ErrWrongUserCode = errors.New("mcplogin: the code does not match a pending sign-in request")
	// ErrTooManyWrongCodes: the wrong-code limit was reached; every pending
	// remote request was cancelled.
	ErrTooManyWrongCodes = errors.New("mcplogin: too many wrong codes; every pending remote sign-in request was cancelled")
)

// RemoteDecision is what the approval recorded.
type RemoteDecision struct {
	Profile   string
	ActorKind string
	ActorName string
}

// RemoteRequest is one remote authorization request (memory only).
type RemoteRequest struct {
	// Handle is the 256-bit request handle the waiting page URL carries.
	Handle         string
	RegistrationID string
	ClientID       string
	RedirectURI    string
	State          string
	CodeChallenge  string
	Resource       string
	Issuer         string
	ReportedName   string
	// RequesterAddr is the address the tunnel reported (display only).
	RequesterAddr string
	// UserCode is the 8-symbol code (normalised form).
	UserCode   string
	Status     Status
	Decision   RemoteDecision
	CreatedAt  time.Time
	ExpiresAt  time.Time // end of the pending life
	DecidedAt  time.Time
	Generation uint64

	cookieHash string
	keepUntil  time.Time // set when it leaves pending/approved
	code       string    // plaintext until delivered
	codeHash   string
	delivered  bool
}

// RemoteDelivery is what the waiting page may show or do.
type RemoteDelivery struct {
	Request RemoteRequest
	Status  Status
	// Bound: the browser holds the request's binding cookie.
	Bound bool
	// Code is set exactly once: the approved request's code, for the bound
	// browser.
	Code string
}

type remoteCode struct {
	handle     string
	expiresAt  time.Time
	delivered  bool
	consumed   bool
	consumedAt time.Time
	generation uint64
}

// RemoteStore holds the remote requests and their codes.
type RemoteStore struct {
	key         []byte
	now         func() time.Time
	newUserCode func() (string, error)

	mu    sync.Mutex
	gen   uint64
	reqs  map[string]*RemoteRequest
	codes map[string]*remoteCode
	// strikes are the wrong-code submissions in the window, keyed by
	// "<handle>|<code>" so a repeated submission counts once.
	strikes map[string]time.Time
}

// NewRemoteStore returns an empty store; now nil means time.Now.
func NewRemoteStore(key []byte, now func() time.Time) *RemoteStore {
	if now == nil {
		now = time.Now
	}
	return &RemoteStore{key: key, now: now, newUserCode: NewUserCode, gen: 1,
		reqs: map[string]*RemoteRequest{}, codes: map[string]*remoteCode{}, strikes: map[string]time.Time{}}
}

// Generation is the current remote-mode generation. Codes issued in an older
// generation are refused (FR-025).
func (s *RemoteStore) Generation() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gen
}

// liveLocked applies lazy expiry and returns the request (nil when gone).
func (s *RemoteStore) liveLocked(handle string) *RemoteRequest {
	r := s.reqs[handle]
	if r == nil {
		return nil
	}
	now := s.now()
	if (r.Status == StatusPending || r.Status == StatusApproved) && !now.Before(r.ExpiresAt) {
		s.finishLocked(r, StatusExpired)
	}
	if !r.keepUntil.IsZero() && !now.Before(r.keepUntil) {
		delete(s.reqs, handle)
		return nil
	}
	return r
}

// finishLocked moves r to a final status and starts its grace period. The
// code is forgotten.
func (s *RemoteStore) finishLocked(r *RemoteRequest, st Status) {
	r.Status = st
	r.code = ""
	if r.DecidedAt.IsZero() {
		r.DecidedAt = s.now()
	}
	r.keepUntil = s.now().Add(RemoteDecidedGrace)
}

func (s *RemoteStore) sweepLocked() {
	now := s.now()
	for h := range s.reqs {
		s.liveLocked(h)
	}
	for k, e := range s.codes {
		if e.consumed {
			if !now.Before(e.consumedAt.Add(TombstoneLifetime)) {
				delete(s.codes, k)
			}
		} else if !now.Before(e.expiresAt) {
			delete(s.codes, k)
		}
	}
	for k, at := range s.strikes {
		if now.Sub(at) >= RemoteWrongCodeWindow {
			delete(s.strikes, k)
		}
	}
}

// Create stores a new pending request built from req and returns it with the
// binding-cookie secret (shown once, to the browser). Handle, user code,
// status and times are assigned here.
func (s *RemoteStore) Create(req RemoteRequest) (RemoteRequest, string, error) {
	handle, err := NewRemoteSecret()
	if err != nil {
		return RemoteRequest{}, "", err
	}
	cookie, err := NewRemoteSecret()
	if err != nil {
		return RemoteRequest{}, "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked()
	total, perClient := 0, 0
	used := map[string]bool{}
	for _, r := range s.reqs {
		if r.Status != StatusPending {
			continue
		}
		total++
		if r.ClientID == req.ClientID {
			perClient++
		}
		used[r.UserCode] = true
	}
	if total >= MaxPendingRemoteRequests {
		return RemoteRequest{}, "", ErrTooManyPending
	}
	if perClient >= MaxPendingRemoteRequestsPerClient {
		return RemoteRequest{}, "", ErrTooManyPendingForClient
	}
	var code string
	for range 16 {
		c, err := s.newUserCode()
		if err != nil {
			return RemoteRequest{}, "", err
		}
		if !used[c] {
			code = c
			break
		}
	}
	if code == "" {
		return RemoteRequest{}, "", errors.New("mcplogin: cannot draw a unique user code")
	}
	now := s.now()
	r := req
	r.Handle = handle
	r.UserCode = code
	r.Status = StatusPending
	r.Decision = RemoteDecision{}
	r.CreatedAt = now
	r.ExpiresAt = now.Add(RequestLifetime)
	r.DecidedAt = time.Time{}
	r.Generation = s.gen
	r.cookieHash = HashSecret(s.key, KindRemoteCookie, cookie)
	r.keepUntil, r.code, r.codeHash, r.delivered = time.Time{}, "", "", false
	s.reqs[handle] = &r
	return r, cookie, nil
}

// Get returns a copy of the request (gone after its grace period).
func (s *RemoteStore) Get(handle string) (RemoteRequest, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.liveLocked(handle)
	if r == nil {
		return RemoteRequest{}, false
	}
	return r.public(), true
}

func (r *RemoteRequest) public() RemoteRequest {
	c := *r
	c.code, c.codeHash, c.cookieHash = "", "", ""
	return c
}

// ListPending returns the pending requests, oldest first.
func (s *RemoteStore) ListPending() []RemoteRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []RemoteRequest
	for h := range s.reqs {
		if r := s.liveLocked(h); r != nil && r.Status == StatusPending {
			out = append(out, r.public())
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].Handle < out[j].Handle
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out
}

// strikeLocked records a wrong code and, at the limit, cancels every pending
// request. It returns the error to report.
func (s *RemoteStore) strikeLocked(key string) error {
	now := s.now()
	for k, at := range s.strikes {
		if now.Sub(at) >= RemoteWrongCodeWindow {
			delete(s.strikes, k)
		}
	}
	if _, seen := s.strikes[key]; !seen {
		s.strikes[key] = now
	}
	if len(s.strikes) >= RemoteWrongCodeLimit {
		for h := range s.reqs {
			if r := s.liveLocked(h); r != nil && r.Status == StatusPending {
				s.finishLocked(r, StatusCancelled)
			}
		}
		s.strikes = map[string]time.Time{}
		return ErrTooManyWrongCodes
	}
	return ErrWrongUserCode
}

// WrongCodeCount is the number of wrong-code strikes in the window.
func (s *RemoteStore) WrongCodeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked()
	return len(s.strikes)
}

// codeEqual compares two normalised user codes in constant time.
func codeEqual(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

// FindByCode returns the handle of the pending request whose user code is
// typed (FR-016 CLI approval by code alone). A code that matches nothing is a
// wrong code.
func (s *RemoteStore) FindByCode(typed string) (string, error) {
	code, ok := NormalizeUserCode(typed)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked()
	found := ""
	if ok {
		// Every pending request is compared, so the time taken does not tell
		// which one matched.
		for h, r := range s.reqs {
			if r.Status == StatusPending && codeEqual(r.UserCode, code) {
				found = h
			}
		}
	}
	if found == "" {
		key := "|" + code
		if !ok {
			key = "|malformed:" + typed
		}
		return "", s.strikeLocked(key)
	}
	return found, nil
}

// Approve approves the pending request handle when typed is its user code;
// otherwise it counts a wrong code. The code is created here and handed out
// only through Deliver.
func (s *RemoteStore) Approve(handle, typed string, d RemoteDecision) error {
	code, err := NewRemoteCode()
	if err != nil {
		return err
	}
	norm, ok := NormalizeUserCode(typed)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked()
	r := s.liveLocked(handle)
	if r == nil {
		return ErrRequestNotFound
	}
	if r.Status != StatusPending {
		if r.Status == StatusCancelled || r.Status == StatusExpired {
			return ErrRequestNotFound
		}
		return ErrAlreadyDecided
	}
	if !ok || !codeEqual(r.UserCode, norm) {
		key := handle + "|" + norm
		if !ok {
			key = handle + "|malformed:" + typed
		}
		return s.strikeLocked(key)
	}
	r.Status = StatusApproved
	r.Decision = d
	r.DecidedAt = s.now()
	r.code = code
	r.codeHash = HashSecret(s.key, KindRemoteCode, code)
	// The code waits for the browser until the request's own expiry; once
	// delivered it lives CodeLifetime.
	s.codes[r.codeHash] = &remoteCode{handle: handle, expiresAt: r.ExpiresAt, generation: s.gen}
	return nil
}

// Deny denies the pending request.
func (s *RemoteStore) Deny(handle string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.liveLocked(handle)
	if r == nil || r.Status == StatusCancelled || r.Status == StatusExpired {
		return ErrRequestNotFound
	}
	if r.Status != StatusPending {
		return ErrAlreadyDecided
	}
	s.finishLocked(r, StatusDenied)
	return nil
}

// Deliver is the waiting page's view of the request. The approved code is
// returned once, and only to the browser that holds the binding cookie.
func (s *RemoteStore) Deliver(handle, cookieSecret string) (RemoteDelivery, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.liveLocked(handle)
	if r == nil {
		return RemoteDelivery{}, ErrRequestNotFound
	}
	bound := cookieSecret != "" && subtle.ConstantTimeCompare(
		[]byte(HashSecret(s.key, KindRemoteCookie, cookieSecret)), []byte(r.cookieHash)) == 1
	out := RemoteDelivery{Request: r.public(), Status: r.Status, Bound: bound}
	if r.Status == StatusApproved && bound && !r.delivered && r.code != "" {
		e := s.codes[r.codeHash]
		if e == nil || e.consumed || e.generation != s.gen {
			return out, nil
		}
		now := s.now()
		e.delivered = true
		e.expiresAt = now.Add(CodeLifetime)
		r.delivered = true
		r.ExpiresAt = e.expiresAt
		out.Code = r.code
		r.code = ""
	}
	return out, nil
}

// Consume exchanges a delivered remote code issued in generation gen (the
// caller's snapshot of Generation). commit runs under the store lock; on
// success the request is consumed and a tombstone is kept. A code presented
// again inside the tombstone window is ErrCodeReused.
func (s *RemoteStore) Consume(code string, gen uint64, commit func(RemoteRequest) error) (RemoteRequest, error) {
	return s.ConsumeChecked(code, gen, nil, commit)
}

// ConsumeChecked is Consume with a precheck that runs under the store lock
// before the code is burned: a precheck refusal (the client may not sign in
// right now, FR-020a) changes nothing, so the same code works once the
// refusal is lifted within its lifetime.
func (s *RemoteStore) ConsumeChecked(code string, gen uint64, precheck, commit func(RemoteRequest) error) (RemoteRequest, error) {
	h := HashSecret(s.key, KindRemoteCode, code)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked()
	now := s.now()
	e := s.codes[h]
	if e == nil {
		return RemoteRequest{}, ErrCodeUnknown
	}
	if e.consumed {
		if now.Before(e.consumedAt.Add(TombstoneLifetime)) {
			return RemoteRequest{}, ErrCodeReused
		}
		delete(s.codes, h)
		return RemoteRequest{}, ErrCodeUnknown
	}
	if !e.delivered || !now.Before(e.expiresAt) || e.generation != s.gen || gen != s.gen {
		return RemoteRequest{}, ErrCodeUnknown
	}
	r := s.liveLocked(e.handle)
	if r == nil || r.Status != StatusApproved {
		delete(s.codes, h)
		return RemoteRequest{}, ErrCodeUnknown
	}
	cp := r.public()
	if precheck != nil {
		if err := precheck(cp); err != nil {
			return RemoteRequest{}, err
		}
	}
	// Single use: burned before the commit, whatever its outcome.
	e.consumed, e.consumedAt = true, now
	if err := commit(cp); err != nil {
		s.finishLocked(r, StatusCancelled)
		return RemoteRequest{}, err
	}
	s.finishLocked(r, StatusConsumed)
	return cp, nil
}

// CancelAll cancels every pending and approved-but-unexchanged request and
// advances the generation, so every outstanding code (an exchange already in
// flight included) is refused.
func (s *RemoteStore) CancelAll() int {
	return s.CancelAllReport(func(RemoteRequest) {})
}

// CancelAllReport is CancelAll that shows each request to report, as it was
// just before its cancellation, in the same critical section.
func (s *RemoteStore) CancelAllReport(report func(RemoteRequest)) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gen++
	return s.cancelWhereLocked(func(r RemoteRequest) bool {
		report(r)
		return true
	})
}

// CancelWhere cancels the pending and approved-but-unexchanged requests match
// selects.
func (s *RemoteStore) CancelWhere(match func(RemoteRequest) bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cancelWhereLocked(match)
}

func (s *RemoteStore) cancelWhereLocked(match func(RemoteRequest) bool) int {
	n := 0
	for h := range s.reqs {
		r := s.liveLocked(h)
		if r == nil || (r.Status != StatusPending && r.Status != StatusApproved) {
			continue
		}
		if match(r.public()) {
			if r.codeHash != "" {
				if e := s.codes[r.codeHash]; e != nil && !e.consumed {
					delete(s.codes, r.codeHash)
				}
			}
			s.finishLocked(r, StatusCancelled)
			n++
		}
	}
	return n
}
