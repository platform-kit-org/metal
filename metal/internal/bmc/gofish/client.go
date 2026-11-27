// Package gofish is the production bmc.Client: stmcginnis/gofish for the typed Redfish
// surface, raw HTTP through the same authenticated client where gofish keeps a link
// private or a vendor leaves the schema (the Huawei OEM #VirtualMedia.VmmControl,
// Supermicro's Oem board serial). Dialects are discovered per endpoint and dispatched
// as data — never assumed from the vendor string.
//
// The standard shape is always a candidate, and where an endpoint offers both a
// standard and a vendor route for the same thing, the vendor route wins: it is the
// one proven on that hardware. An endpoint with no vendor routes — a BMC that just
// follows the specification — is served by the standard ones alone.
//
// The files split by resource: this one holds the connection, the shared request
// helpers and the inventory reads; media.go, firmware.go, bios.go, accounts.go,
// identity.go and ntp.go hold one concern each.
package gofish

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	gf "github.com/stmcginnis/gofish"
	"github.com/stmcginnis/gofish/schemas"
	"k8s.io/utils/ptr"

	"github.com/dennisklein/platform-kit/metal/internal/bmc"
	"github.com/dennisklein/platform-kit/metal/internal/poll"
	"github.com/dennisklein/platform-kit/metal/internal/redact"
)

type Config struct {
	Endpoint string // https://[2001:db8:0:100::14]:443 or http://127.0.0.1:8000 (sim)
	Username string
	Password string
	Insecure bool // skip TLS verification (lab BMCs with self-signed certs)
	// RootCAs pins the server-certificate trust anchors (the site's internal CA
	// on real BMCs). Wins over PinnedKeys and Insecure when set.
	RootCAs *x509.CertPool
	// PinnedKeys are the BMC keys the session accepts, in the form of
	// PublicKeyPin, when no CA checks the certificate. A BMC that presents
	// another key fails the handshake, before any credential is sent. Wins
	// over Insecure when set.
	PinnedKeys []string
	// ReadOnly refuses every request that could change the BMC, with
	// ErrReadOnly — the read-only rail: pointing the client at real hardware
	// is safe by construction until explicitly unlocked. Only GET and HEAD
	// go out, and the login and logout of the session.
	ReadOnly bool
	// RequestTimeout bounds one request, from the send to the last byte of
	// the answer. Zero is DefaultRequestTimeout. A request that uploads a
	// large body (a firmware image) gets UploadTimeout instead.
	RequestTimeout time.Duration
	// Dial, when set, opens each connection of the session in place of a
	// direct dial, and no proxy is used: pk-metal boot dials through its
	// relay.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
}

// DefaultRequestTimeout bounds one Redfish request. A BMC that completes
// the TLS handshake and then stops answering (a wedged web server, a
// manager in the middle of a reboot) must not hold the caller forever.
const DefaultRequestTimeout = 30 * time.Second

// UploadTimeout bounds one request whose body is larger than bulkBody: a
// firmware push over a slow management link takes minutes.
const UploadTimeout = 15 * time.Minute

// bulkBody is the request body size from which UploadTimeout applies.
const bulkBody = 1 << 20

type client struct {
	api *gf.APIClient
	svc *gf.Service
	// auth is how the requests authenticate: AuthSession or AuthBasic.
	auth string
	// renew logs in again when the manager forgets the session.
	renew *renewal

	// Where the manager, the chassis and the services live does not change
	// while a session lasts, so each is looked up once per session. The
	// resources themselves are read fresh on each call.
	memo struct {
		sync.Mutex
		root       *rootLinks
		manager    *managerFound
		chassisURI *string
		update     *updateService
		mediaColl  *string
	}
}

// once returns the value in slot, or finds it and keeps it there for the
// session. A failure is not kept: the next call looks again.
func once[T any](mu *sync.Mutex, slot **T, find func() (T, error)) (T, error) {
	mu.Lock()
	kept := *slot
	mu.Unlock()
	if kept != nil {
		return *kept, nil
	}
	v, err := find()
	if err != nil {
		return v, err
	}
	mu.Lock()
	*slot = &v
	mu.Unlock()
	return v, nil
}

// rootLinks are the service root's links this package follows.
type rootLinks struct {
	Chassis            ref `json:"Chassis"`
	Managers           ref `json:"Managers"`
	Systems            ref `json:"Systems"`
	CertificateService ref `json:"CertificateService"`
}

// root reads the service root's links, once per session.
func (c *client) root() (rootLinks, error) {
	return once(&c.memo.Mutex, &c.memo.root, func() (r rootLinks, err error) {
		if _, err := c.getJSON(c.svc.ODataID, &r); err != nil {
			return r, fmt.Errorf("bmc: service root: %w", err)
		}
		return r, nil
	})
}

// ErrReadOnly is the answer of a read-only client to a request that could
// change the BMC.
var ErrReadOnly = errors.New("bmc: mutating call refused (read-only client)")

// Connect dials the endpoint and returns a bmc.Client.
//
// The client logs in with a Redfish session where the service offers one:
// the password crosses the wire once, in the login, and every request after
// it carries the session token (X-Auth-Token) instead. Close deletes the
// session. A service that links no Sessions collection, or that refuses the
// login for another reason than the credentials, gets HTTP Basic on every
// request instead; Authentication reports which one the client uses, so that
// the caller can say so. A login that the service refuses for the
// credentials (401) is returned as such: Basic would only send the same
// wrong password again.
//
// gofish binds ctx to every request of the session, so cancelling ctx ends
// the request in flight. Each request is also bounded on its own (see
// Config.RequestTimeout). The session keeps its connections open between
// requests: a TLS handshake with a BMC costs up to a second, and the small
// connection tables of some BMCs fill up when every request opens a new one.
func Connect(ctx context.Context, cfg Config) (bmc.Client, error) {
	// The transport is built here, not left to gofish, so that every
	// response passes the guard below, gofish's own reads included. It is
	// cloned from the default transport, as gofish does for its own client,
	// so a proxy and the dial and handshake timeouts are kept. Each session
	// gets its own clone: gofish's own default shares the default transport's
	// TLS config by pointer and sets InsecureSkipVerify on it, which would
	// turn off certificate checks process-wide and race between sessions.
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ForceAttemptHTTP2 = true
	t.TLSClientConfig = clientTLS(cfg)
	if cfg.Dial != nil {
		t.DialContext, t.Proxy = cfg.Dial, nil
	}
	timeout := cmp.Or(cfg.RequestTimeout, DefaultRequestTimeout)
	// The header timeout starts after the request body is sent, so it also
	// holds for an upload.
	t.ResponseHeaderTimeout = timeout
	g := &guard{next: t, timeout: timeout, renew: &renewal{}, readOnly: cfg.ReadOnly}
	g.renew.send = g.send
	hc := &http.Client{Transport: g}
	fail := func(err error) (bmc.Client, error) {
		t.CloseIdleConnections()
		// A refused login can echo the password.
		return nil, redact.Error(fmt.Errorf("bmc: connect %s: %w", cfg.Endpoint, err), cfg.Password)
	}

	// The service root is public: it is read before any credential is sent,
	// to learn whether the service offers sessions.
	root, err := readServiceRoot(ctx, hc, cfg.Endpoint)
	if err != nil {
		return fail(err)
	}
	g.sessions = root.Links.Sessions.ODataID
	gcfg := gf.ClientConfig{
		Endpoint:         cfg.Endpoint,
		Username:         cfg.Username,
		Password:         cfg.Password,
		HTTPClient:       hc,
		ReuseConnections: true,
	}
	auth := AuthNone
	var api *gf.APIClient
	if cfg.Username != "" && root.Links.Sessions.ODataID != "" {
		api, err = gf.ConnectContext(ctx, gcfg)
		if err == nil {
			if s, serr := api.GetSession(); serr != nil || s.Token == "" {
				// A login that answers without a token leaves gofish with
				// no credential at all: Basic takes over.
				api.Logout()
				api = nil
			} else {
				auth = AuthSession
				g.renew.arm(strings.TrimRight(cfg.Endpoint, "/")+root.Links.Sessions.ODataID,
					cfg.Username, cfg.Password)
			}
		} else if LoginRefused(err) || statusOf(err) == 0 {
			// Refused credentials, or no answer at all: Basic would fare
			// no better.
			return fail(err)
		}
	}
	if api == nil {
		gcfg.BasicAuth = cfg.Username != ""
		if gcfg.BasicAuth {
			auth = AuthBasic
		}
		if api, err = gf.ConnectContext(ctx, gcfg); err != nil {
			return fail(err)
		}
	}
	c := &client{api: api, svc: api.GetService(), auth: auth, renew: g.renew}
	c.memo.root = &root.rootLinks
	return c, nil
}

// clientTLS is the TLS policy of a session: the pinned CAs, else the pinned
// keys, else no check at all where the caller asked for that, else the
// system's CAs (nil).
func clientTLS(cfg Config) *tls.Config {
	switch {
	case cfg.RootCAs != nil:
		return &tls.Config{RootCAs: cfg.RootCAs, MinVersion: tls.VersionTLS12}
	case len(cfg.PinnedKeys) > 0:
		pins := slices.Clone(cfg.PinnedKeys)
		return &tls.Config{
			// The chain is not checked: a pinned BMC certificate is usually
			// self-signed. VerifyConnection checks the key instead, and runs
			// on every handshake, a resumed one included.
			InsecureSkipVerify: true, //nolint:gosec // the key is checked below
			MinVersion:         tls.VersionTLS12,
			VerifyConnection: func(cs tls.ConnectionState) error {
				if len(cs.PeerCertificates) == 0 {
					return errors.New("bmc: the BMC presents no certificate")
				}
				if got := PublicKeyPin(cs.PeerCertificates[0]); !slices.Contains(pins, got) {
					return &KeyMismatchError{Presented: got}
				}
				return nil
			},
		}
	case cfg.Insecure:
		// Lab BMCs with self-signed certs, asked for by the caller.
		return &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12} //nolint:gosec
	}
	return nil
}

// PublicKeyPin is how a pin names a certificate's key: "sha256:" and the hex
// SHA-256 of its SubjectPublicKeyInfo. It is what
//
//	openssl x509 -pubkey -noout | openssl pkey -pubin -outform der | sha256sum
//
// prints for the certificate.
func PublicKeyPin(c *x509.Certificate) string {
	sum := sha256.Sum256(c.RawSubjectPublicKeyInfo)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// KeyMismatchError is a BMC that presents a key the session does not pin.
type KeyMismatchError struct {
	// Presented is the key the BMC presented, as PublicKeyPin names it.
	Presented string
}

func (e *KeyMismatchError) Error() string {
	return "bmc: the BMC presents key " + e.Presented + ", which is not pinned"
}

// Authentication values: how a client authenticates its requests.
const (
	// AuthSession: a Redfish session; each request carries its token.
	AuthSession = "Session"
	// AuthBasic: HTTP Basic; each request carries the password.
	AuthBasic = "Basic"
	// AuthNone: no credential was given.
	AuthNone = ""
)

// Authentication reports how a client from Connect authenticates its
// requests: AuthSession or AuthBasic. It is AuthNone for a client that
// Connect did not make, or that got no credential.
func Authentication(cl bmc.Client) string {
	if c, ok := cl.(*client); ok {
		return c.auth
	}
	return AuthNone
}

// serviceRoot is the part of the service root Connect reads before it logs
// in.
type serviceRoot struct {
	rootLinks
	Links struct {
		Sessions ref `json:"Sessions"`
	} `json:"Links"`
}

// readServiceRoot reads the public service root, without credentials.
func readServiceRoot(ctx context.Context, hc *http.Client, endpoint string) (serviceRoot, error) {
	var root serviceRoot
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(endpoint, "/")+"/redfish/v1/", nil)
	if err != nil {
		return root, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return root, err
	}
	defer resp.Body.Close()
	body, err := readBody(resp.Body)
	if err != nil {
		return root, err
	}
	if resp.StatusCode/100 != 2 {
		return root, fmt.Errorf("service root: %s", resp.Status)
	}
	if err := json.Unmarshal(body, &root); err != nil {
		return root, fmt.Errorf("service root: %w", err)
	}
	return root, nil
}

// Close logs out and closes the connections the session kept open. Each
// session has a transport of its own, so nothing else would close them.
func (c *client) Close() error {
	if c.auth == AuthSession && !c.renew.logout() {
		c.api.Logout()
	}
	c.api.HTTPClient.CloseIdleConnections()
	return nil
}

// ref is a Redfish link: {"@odata.id": "..."}.
type ref struct {
	ODataID string `json:"@odata.id"`
}

// getRaw reads a resource and reports its ETag — the response header where
// the service sends one, the @odata.etag property otherwise.
func (c *client) getRaw(uri string) (body []byte, etag string, err error) {
	resp, err := c.api.Get(uri)
	if err != nil {
		return nil, "", at(http.MethodGet, uri, err)
	}
	defer resp.Body.Close()
	if body, err = readBody(resp.Body); err != nil {
		return nil, "", fmt.Errorf("%s: %w", uri, err)
	}
	if etag = resp.Header.Get("ETag"); etag == "" {
		var tagged struct {
			ETag string `json:"@odata.etag"`
		}
		_ = json.Unmarshal(body, &tagged)
		etag = tagged.ETag
	}
	return body, stripGzipSuffix(etag), nil
}

// maxBodyBytes caps a response body read here. The largest resource read
// raw is a few hundred KiB; a BMC that sends more is broken, and must not
// make the operator hold an unbounded body in memory.
const maxBodyBytes = 32 << 20

// readBody reads a response body of at most maxBodyBytes.
func readBody(r io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, maxBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxBodyBytes {
		return nil, fmt.Errorf("response body over %d MiB", maxBodyBytes>>20)
	}
	return body, nil
}

// guard checks every response before gofish or this package decodes it.
// The body is read in full, up to maxBodyBytes, so no read holds an unbounded
// body. A successful GET must answer with a JSON object, as every Redfish
// resource is one: gofish decodes a JSON null into a nil collection and then
// dereferences it in a goroutine of its own, which no recover in the caller
// can catch, so such an answer must never reach it.
//
// The guard also bounds each request, the body read included: gofish sets no
// deadline of its own. It renews a session that the manager forgot (see
// renewal). And it is the read-only rail: every request of the client passes
// it, so a method that forgets to ask cannot write.
type guard struct {
	next     http.RoundTripper
	timeout  time.Duration
	renew    *renewal
	readOnly bool
	sessions string // the path of the Sessions collection; "" when none
}

func (g *guard) RoundTrip(req *http.Request) (*http.Response, error) {
	if g.readOnly && req.Method != http.MethodGet && req.Method != http.MethodHead &&
		(g.sessions == "" || !strings.HasPrefix(req.URL.Path, g.sessions)) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, ErrReadOnly
	}
	if !g.renew.covers(req) {
		return g.send(req)
	}
	token := g.renew.current(req.Header.Get("X-Auth-Token"))
	resp, err := g.send(withToken(req, token, nil))
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	body, ok := replayBody(req)
	if !ok {
		return resp, nil
	}
	fresh, ok := g.renew.renew(req.Context(), token)
	if !ok {
		return resp, nil
	}
	_ = resp.Body.Close()
	return g.send(withToken(req, fresh, body))
}

// send is one bounded request and its checked answer.
func (g *guard) send(req *http.Request) (*http.Response, error) {
	timeout := g.timeout
	if req.ContentLength > bulkBody {
		timeout = max(timeout, UploadTimeout)
	}
	ctx, cancel := context.WithTimeout(req.Context(), timeout)
	defer cancel()
	resp, err := g.next.RoundTrip(req.WithContext(ctx))
	if err != nil {
		return resp, g.explain(ctx, req, timeout, err)
	}
	if resp.Body == nil {
		return resp, nil
	}
	body, err := readBody(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return nil, g.explain(ctx, req, timeout, err)
	}
	if req.Method == http.MethodGet && resp.StatusCode/100 == 2 &&
		resp.StatusCode != http.StatusAccepted && !jsonObjectOrEmpty(body) {
		return nil, errors.New("answer is not a JSON object")
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	return resp, nil
}

// explain names the request timeout when it, and not the caller, ended the
// request.
func (*guard) explain(ctx context.Context, req *http.Request, timeout time.Duration, err error) error {
	var ne net.Error
	timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout())
	if timedOut && req.Context().Err() == nil {
		return fmt.Errorf("no answer within %s: %w", timeout, err)
	}
	return err
}

// CloseIdleConnections closes the kept-open connections of the transport
// underneath, so that http.Client.CloseIdleConnections reaches them.
func (g *guard) CloseIdleConnections() {
	if c, ok := g.next.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// jsonObjectOrEmpty reports whether body is empty or one valid JSON object.
func jsonObjectOrEmpty(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	return len(trimmed) == 0 || (trimmed[0] == '{' && json.Valid(trimmed))
}

// stripGzipSuffix removes the "-gzip" that Apache mod_deflate appends inside
// the ETag of a compressed response. The backend compares If-Match against
// the plain tag, so echoing the suffixed one is a 412 on every attempt. This
// is the trim gofish applies to typed entities (sanitizeETag).
func stripGzipSuffix(etag string) string {
	if strings.HasSuffix(etag, `-gzip"`) {
		return strings.TrimSuffix(etag, `-gzip"`) + `"`
	}
	return etag
}

// getJSON reads a resource into v (nil to read only the ETag).
func (c *client) getJSON(uri string, v any) (etag string, err error) {
	body, etag, err := c.getRaw(uri)
	if err != nil {
		return "", err
	}
	if v != nil {
		if err := json.Unmarshal(body, v); err != nil {
			return "", fmt.Errorf("%s: %w", uri, err)
		}
	}
	return etag, nil
}

// patch updates a resource the way the specification asks for it: with the
// resource's current ETag as If-Match wherever the resource has one. Some
// services refuse a PATCH without it (428). A tag that went stale between the
// read and the write (412) is re-read once.
func (c *client) patch(uri string, body any) error {
	for attempt := 0; ; attempt++ {
		etag, err := c.getJSON(uri, nil)
		if err != nil {
			return err
		}
		var headers map[string]string
		if etag != "" {
			headers = map[string]string{"If-Match": etag}
		}
		resp, err := c.api.PatchWithHeaders(uri, body, headers)
		if err == nil {
			resp.Body.Close()
			return nil
		}
		if attempt > 0 || statusOf(err) != http.StatusPreconditionFailed {
			return at(http.MethodPatch, uri, err)
		}
	}
}

// at names the request of an error for an HTTP status, which gofish makes
// without it. Any other error is a *url.Error, which names it already.
func at(method, uri string, err error) error {
	if statusOf(err) == 0 {
		return err
	}
	return fmt.Errorf("%s %s: %w", method, uri, err)
}

// statusOf is the HTTP status behind a gofish error; 0 when the request never
// got an answer.
func statusOf(err error) int {
	var re *schemas.Error
	if errors.As(err, &re) {
		return re.HTTPReturnedStatusCode
	}
	return 0
}

// Busy reports whether err is a manager, or a proxy in front of it, saying
// it cannot serve the request now: 429 Too Many Requests, 502 Bad Gateway,
// 503 Service Unavailable or 504 Gateway Timeout. Managers answer so while
// their Redfish service restarts, while a job holds them, or when their
// sessions are used up. The request did not run; asking again later is the
// remedy, as for a connection that was refused.
func Busy(err error) bool {
	switch statusOf(err) {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// LoginRefused reports whether err is a manager refusing the credentials of
// a request (401). Every refused login counts towards the manager's lockout,
// so a caller backs off a credential that got this answer.
func LoginRefused(err error) bool {
	return statusOf(err) == http.StatusUnauthorized
}

// members lists a collection's member URIs in the order the service serves
// them. gofish's own collection walks fetch concurrently and hand members back
// in completion order, so wherever order carries meaning the walk happens here.
func (c *client) members(uri string) ([]string, error) {
	var doc struct {
		Members []ref `json:"Members"`
	}
	if _, err := c.getJSON(uri, &doc); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(doc.Members))
	for _, m := range doc.Members {
		out = append(out, m.ODataID)
	}
	return out, nil
}

// errTaskLost is a task monitor that stopped answering: gone, refused or
// unreachable. For most operations that is a failure; for one that reboots
// the manager it is the expected end.
var errTaskLost = errors.New("bmc: task monitor lost")

// pollTask follows a task monitor to the end of the operation.
func (c *client) pollTask(ctx context.Context, uri string) error {
	return poll.Until(ctx, taskBackoff, func(context.Context) (bool, error) {
		resp, err := c.api.Get(uri)
		if err != nil {
			return false, fmt.Errorf("%w: %s: %v", errTaskLost, uri, err)
		}
		body, err := readBody(resp.Body)
		resp.Body.Close()
		if err != nil {
			return false, fmt.Errorf("bmc: task %s: %w", uri, err)
		}
		task, err := decodeTask(body)
		if err != nil {
			if resp.StatusCode == http.StatusAccepted {
				// Still running; a monitor that answers 202 has not ended.
				return false, nil
			}
			return false, fmt.Errorf("bmc: task %s: %w", uri, err)
		}
		switch task.TaskState {
		case "Completed":
			// The specification ends a failure as Exception. Some services
			// end it as Completed, and say Critical in TaskStatus.
			if strings.EqualFold(task.TaskStatus, "Critical") {
				return false, fmt.Errorf("bmc: task %s: Completed with status Critical %s", uri, task.why())
			}
			return true, nil
		case "Exception", "Killed", "Cancelled":
			return false, fmt.Errorf("bmc: task %s: %s %s", uri, task.TaskState, task.why())
		case "":
			// A task monitor answers 202 while the operation runs and with the
			// operation's own response once it is done — which is no Task.
			return resp.StatusCode != http.StatusAccepted, nil
		}
		return false, nil
	})
}

// taskAnswer is what pollTask reads from a task monitor.
type taskAnswer struct {
	TaskState  string
	TaskStatus string
	Messages   []struct{ Message string }
}

// why is the reason text of the task's messages.
func (t taskAnswer) why() string {
	var why []string
	for _, m := range t.Messages {
		why = append(why, m.Message)
	}
	return strings.Join(why, "; ")
}

// decodeTask reads a task monitor's answer. An empty body or a JSON object
// with no TaskState is the operation's own response. Anything else that
// cannot be read for sure is an error, never a finished task: a cut-off
// {"TaskState":"Exception" must not read as success. encoding/json matches
// keys without case, so every spelling of TaskState is checked, and two that
// disagree are refused.
func decodeTask(body []byte) (taskAnswer, error) {
	var task taskAnswer
	if len(bytes.TrimSpace(body)) == 0 {
		return task, nil
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil {
		return task, fmt.Errorf("unreadable task monitor answer: %w", err)
	}
	state, seen := "", false
	for k, v := range doc {
		if !strings.EqualFold(k, "TaskState") {
			continue
		}
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return task, fmt.Errorf("TaskState is not a string: %s", v)
		}
		if seen && s != state {
			return task, fmt.Errorf("TaskState given twice: %q and %q", state, s)
		}
		if s == "" {
			return task, errors.New("TaskState is empty")
		}
		state, seen = s, true
	}
	// Messages are only the reason text; a body whose Messages do not decode
	// still has a readable TaskState.
	_ = json.Unmarshal(body, &task)
	task.TaskState = state
	return task, nil
}

// taskBackoff paces task and CSR polling. It starts short and backs off: a
// task on a real manager runs for minutes, one on the sim for milliseconds.
var taskBackoff = poll.Backoff{Initial: 50 * time.Millisecond, Max: 2 * time.Second, Factor: 2}

// pollAccepted follows the task behind a raw response, if the response was a
// 202. Some firmwares answer the same action synchronously.
func (c *client) pollAccepted(ctx context.Context, resp *http.Response) error {
	if resp.StatusCode != http.StatusAccepted {
		return nil
	}
	return c.followTask(ctx, schemas.ParseTaskMonitorInfo(c.api, resp))
}

// followTask polls the monitor of an asynchronous answer, if the answer was
// one. The monitor is the Location header, as the specification asks; a
// service that leaves the header out names the Task in the body instead: its
// TaskMonitor, else its own @odata.id. A body that is no Task names no
// monitor.
func (c *client) followTask(ctx context.Context, info *schemas.TaskMonitorInfo) error {
	if info == nil {
		return nil
	}
	uri := info.TaskMonitor
	if t := info.Task; uri == "" && t != nil && (strings.HasPrefix(t.ODataType, "#Task.") || t.TaskState != "") {
		uri = cmp.Or(t.TaskMonitor, t.ODataID)
	}
	if uri == "" {
		return nil
	}
	return c.pollTask(ctx, uri)
}

// firstReadable walks the candidates and then the members of a collection,
// in the order the service lists them, and returns the first one that read
// accepts. The collection is listed only when no candidate reads. A member
// that fails to read is skipped, so one broken member does not hide a good
// one; the first failure is the error when none reads.
func (c *client) firstReadable(what, coll string, prefer []string, read func(uri string) error) (string, error) {
	var first error
	walk := func(uris []string) string {
		for _, uri := range uris {
			if uri == "" {
				continue
			}
			err := read(uri)
			if err == nil {
				return uri
			}
			first = cmp.Or(first, err)
		}
		return ""
	}
	if uri := walk(prefer); uri != "" {
		return uri, nil
	}
	if coll != "" {
		members, err := c.members(coll)
		first = cmp.Or(first, err)
		if uri := walk(members); uri != "" {
			return uri, nil
		}
	}
	if first != nil {
		return "", fmt.Errorf("bmc: %s: %w", what, first)
	}
	return "", fmt.Errorf("bmc: endpoint exposes no %s", what)
}

// managerFound is where the manager lives, and the manager resource as
// first read: only its links are taken from it.
type managerFound struct {
	uri string
	doc []byte
}

// findManager finds the manager once per session: the first member of the
// Managers collection that reads.
func (c *client) findManager() (managerFound, error) {
	return once(&c.memo.Mutex, &c.memo.manager, func() (m managerFound, err error) {
		root, err := c.root()
		if err != nil {
			return m, err
		}
		m.uri, err = c.firstReadable("managers", root.Managers.ODataID, nil, func(uri string) (err error) {
			m.doc, _, err = c.getRaw(uri)
			return err
		})
		return m, err
	})
}

// manager reads the manager, fresh.
func (c *client) manager() (*schemas.Manager, error) {
	found, err := c.findManager()
	if err != nil {
		return nil, err
	}
	m, err := schemas.GetManager(c.api, found.uri)
	if err != nil {
		return nil, fmt.Errorf("bmc: manager: %w", err)
	}
	return m, nil
}

// managerDoc decodes the manager resource, as read once per session, into
// v. It is for the links of the manager (to the media collection, the
// network protocol, the OEM services), which do not change while a session
// lasts; a property that does is read with manager.
func (c *client) managerDoc(v any) error {
	found, err := c.findManager()
	if err != nil {
		return err
	}
	if err := json.Unmarshal(found.doc, v); err != nil {
		return fmt.Errorf("bmc: manager: %w", err)
	}
	return nil
}

func (c *client) Manager(ctx context.Context) (bmc.Manager, error) {
	m, err := c.manager()
	if err != nil {
		return bmc.Manager{}, err
	}
	out := bmc.Manager{
		FirmwareVersion: m.FirmwareVersion,
		Vendor:          c.vendor(m),
		Hostname:        c.managerHostname(m),
		LastResetTime:   parseResetTime(m.LastResetTime),
	}
	if nics, err := m.EthernetInterfaces(); err == nil {
		slices.SortFunc(nics, func(a, b *schemas.EthernetInterface) int { return compareIDs(a.ID, b.ID) })
		for _, n := range nics {
			if n.MACAddress != "" {
				out.MAC = strings.ToLower(n.MACAddress)
				break
			}
		}
	}
	return out, nil
}

// vendor names the endpoint's maker: ServiceRoot.Vendor where the service
// states it, the key of the Manager's Oem block otherwise (the iBMC), the
// Manager's Manufacturer as the last resort.
func (c *client) vendor(m *schemas.Manager) string {
	if c.svc.Vendor != "" {
		return c.svc.Vendor
	}
	if v := oemVendor(m.OEM); v != "" {
		return v
	}
	return m.Manufacturer
}

// managerHostname reads the manager's host name: HostName on the raw Manager
// resource (where the iBMC puts it, stamped with the chassis serial — not in
// the schema), the NetworkProtocol resource's HostName otherwise (where the
// schema puts it).
func (c *client) managerHostname(m *schemas.Manager) string {
	var doc struct{ HostName string }
	if json.Unmarshal(m.RawData, &doc) == nil && doc.HostName != "" {
		return doc.HostName
	}
	if np, err := m.NetworkProtocol(); err == nil && np != nil {
		return np.HostName
	}
	return ""
}

// chassisURI finds the chassis once per session. A BMC can serve more than
// one (a board and a storage enclosure), and their order in the collection
// is not a fact about the machine, so the chassis the first system links
// comes first. The members of the Chassis collection, in the order the
// service lists them, follow.
func (c *client) chassisURI() (string, error) {
	return once(&c.memo.Mutex, &c.memo.chassisURI, func() (string, error) {
		root, err := c.root()
		if err != nil {
			return "", err
		}
		return c.firstReadable("chassis", root.Chassis.ODataID, c.systemChassisLinks(root), func(uri string) error {
			_, err := c.getJSON(uri, nil)
			return err
		})
	})
}

// systemChassisLinks lists the chassis the first system names in
// Links.Chassis; none when that cannot be read.
func (c *client) systemChassisLinks(root rootLinks) []string {
	if root.Systems.ODataID == "" {
		return nil
	}
	systems, err := c.members(root.Systems.ODataID)
	if err != nil || len(systems) == 0 {
		return nil
	}
	var doc struct {
		Links struct {
			Chassis []ref `json:"Chassis"`
		} `json:"Links"`
	}
	if _, err := c.getJSON(systems[0], &doc); err != nil {
		return nil
	}
	out := make([]string, 0, len(doc.Links.Chassis))
	for _, r := range doc.Links.Chassis {
		out = append(out, r.ODataID)
	}
	return out
}

// chassis reads the chassis, fresh.
func (c *client) chassis() (*schemas.Chassis, error) {
	uri, err := c.chassisURI()
	if err != nil {
		return nil, err
	}
	ch, err := schemas.GetChassis(c.api, uri)
	if err != nil {
		return nil, fmt.Errorf("bmc: chassis: %w", err)
	}
	return ch, nil
}

func (c *client) Chassis(ctx context.Context) (bmc.Chassis, error) {
	ch, err := c.chassis()
	if err != nil {
		return bmc.Chassis{}, err
	}
	out := bmc.Chassis{Model: ch.Model, BoardSerial: ch.SerialNumber}
	// The X12 sweep order: Oem.Supermicro.BoardSerialNumber wins, plain
	// SerialNumber is the fallback.
	var oem struct {
		Supermicro struct {
			BoardSerialNumber string
		}
	}
	if len(ch.OEM) > 0 && json.Unmarshal(ch.OEM, &oem) == nil && oem.Supermicro.BoardSerialNumber != "" {
		out.BoardSerial = oem.Supermicro.BoardSerialNumber
	}
	if adapters, err := ch.NetworkAdapters(); err == nil {
		slices.SortFunc(adapters, func(a, b *schemas.NetworkAdapter) int { return compareIDs(a.ID, b.ID) })
		for _, a := range adapters {
			out.Adapters = append(out.Adapters, bmc.Adapter{
				Model:    a.Model,
				PortMACs: adapterPortMACs(a),
			})
		}
	}
	return out, nil
}

// adapterPortMACs reads an adapter's port MACs from where the specification
// puts them: the Ethernet block of each NetworkDeviceFunction. An adapter that
// serves no functions is asked for the deprecated NetworkPort resources
// instead, whose AssociatedNetworkAddresses carry the same fact (the iBMC).
// Best effort — an adapter that serves neither has no MACs to report.
func adapterPortMACs(a *schemas.NetworkAdapter) []string {
	var macs []string
	if fns, err := a.NetworkDeviceFunctions(); err == nil {
		slices.SortFunc(fns, func(x, y *schemas.NetworkDeviceFunction) int { return compareIDs(x.ID, y.ID) })
		for _, fn := range fns {
			if mac := cmp.Or(fn.Ethernet.MACAddress, fn.Ethernet.PermanentMACAddress); mac != "" {
				macs = append(macs, strings.ToLower(mac))
			}
		}
	}
	if len(macs) > 0 {
		return macs
	}
	if ports, err := a.NetworkPorts(); err == nil {
		slices.SortFunc(ports, func(x, y *schemas.NetworkPort) int { return compareIDs(x.ID, y.ID) })
		for _, p := range ports {
			for _, addr := range p.AssociatedNetworkAddresses {
				macs = append(macs, strings.ToLower(addr))
			}
		}
	}
	return macs
}

func (c *client) Systems(ctx context.Context) ([]bmc.System, error) {
	systems, err := c.svc.Systems()
	if err != nil {
		return nil, fmt.Errorf("bmc: systems: %w", err)
	}
	slices.SortFunc(systems, func(a, b *schemas.ComputerSystem) int { return compareIDs(a.ID, b.ID) })
	var out []bmc.System
	for _, s := range systems {
		sys := bmc.System{
			ID:            s.ID,
			UUID:          s.UUID,
			SerialNumber:  s.SerialNumber,
			Manufacturer:  s.Manufacturer,
			Model:         s.Model,
			PowerState:    bmc.PowerState(s.PowerState),
			LastResetTime: parseResetTime(s.LastResetTime),
			MemoryGiB:     int(ptr.Deref(s.MemorySummary.TotalSystemMemoryGiB, 0)),
			CPUModel:      s.ProcessorSummary.Model,
			CPUCount:      int(ptr.Deref(s.ProcessorSummary.Count, 0)),
			BootProgress:  string(s.BootProgress.LastState),
			BootOverride: bmc.BootOverride{
				Target:  string(s.Boot.BootSourceOverrideTarget),
				Enabled: string(s.Boot.BootSourceOverrideEnabled),
				Mode:    string(s.Boot.BootSourceOverrideMode),
			},
		}
		for _, t := range s.Boot.AllowableBootSourceOverrideTargetValues {
			sys.BootTargets = append(sys.BootTargets, string(t))
		}
		if nics, err := s.EthernetInterfaces(); err == nil {
			slices.SortFunc(nics, func(a, b *schemas.EthernetInterface) int { return compareIDs(a.ID, b.ID) })
			for _, n := range nics {
				sys.NICs = append(sys.NICs, bmc.NIC{ID: n.ID, MAC: strings.ToLower(n.MACAddress)})
			}
		}
		sys.Drives = c.sweepDrives(s)
		out = append(out, sys)
	}
	return out, nil
}

// sweepDrives collects drives from both places they live: the system's Storage
// subsystems first (the specified location), then the chassis (where the
// captured vendors keep direct-attach NVMe). A drive seen in both places is
// kept once: the same resource, or the same serial number. A drive with no
// serial number (a virtual disk, a drive of a machine that is off) is told
// apart by its resource alone, so two such drives stay two.
func (c *client) sweepDrives(s *schemas.ComputerSystem) []bmc.Drive {
	seenID, seenSerial := map[string]bool{}, map[string]bool{}
	var out []bmc.Drive
	add := func(d *schemas.Drive) {
		if d == nil || seenID[d.ODataID] || (d.SerialNumber != "" && seenSerial[d.SerialNumber]) {
			return
		}
		seenID[d.ODataID] = true
		if d.SerialNumber != "" {
			seenSerial[d.SerialNumber] = true
		}
		out = append(out, bmc.Drive{
			Model:       d.Model,
			Serial:      d.SerialNumber,
			CapacityGiB: ptr.Deref(d.CapacityBytes, 0) >> 30,
			MediaType:   string(d.MediaType),
			Protocol:    string(d.Protocol),
		})
	}
	// gofish reads collection members in parallel, so the order it returns
	// them in changes from call to call: sort by resource ID first.
	byID := func(drives []*schemas.Drive) {
		slices.SortFunc(drives, func(a, b *schemas.Drive) int { return compareIDs(a.ODataID, b.ODataID) })
	}
	if storage, err := s.Storage(); err == nil {
		slices.SortFunc(storage, func(a, b *schemas.Storage) int { return compareIDs(a.ODataID, b.ODataID) })
		for _, st := range storage {
			if drives, err := st.Drives(); err == nil {
				byID(drives)
				for _, d := range drives {
					add(d)
				}
			}
		}
	}
	if ch, err := c.chassis(); err == nil {
		if drives, err := ch.Drives(); err == nil {
			byID(drives)
			for _, d := range drives {
				add(d)
			}
		}
	}
	return out
}

func (c *client) Capabilities(ctx context.Context) (bmc.Capabilities, error) {
	media, err := c.Media(ctx)
	if err != nil {
		return bmc.Capabilities{}, err
	}
	caps := bmc.Capabilities{
		MediaDialect:    map[string]bmc.MediaDialect{},
		UpdateDialect:   c.updateDialect(),
		IdentityDialect: c.identityDialect(),
	}
	for _, m := range media {
		switch {
		case m.InsertStandard:
			caps.MediaDialect[m.ID] = bmc.DialectStandard
		case slices.Contains(m.OemActions, vmmControlAction):
			caps.MediaDialect[m.ID] = bmc.DialectVmmControl
		default:
			caps.MediaDialect[m.ID] = bmc.DialectNone
		}
	}
	return caps, nil
}

// systemByID reads one system. The URI that ends in the id is asked first,
// as that is where services put it; the members of the Systems collection
// follow only when it does not read as that system.
func (c *client) systemByID(id string) (*schemas.ComputerSystem, error) {
	if id == "" {
		return nil, errors.New("bmc: no system id")
	}
	root, err := c.root()
	if err != nil {
		return nil, err
	}
	var s *schemas.ComputerSystem
	_, err = c.firstReadable(fmt.Sprintf("system %q", id), root.Systems.ODataID,
		[]string{path.Join(root.Systems.ODataID, url.PathEscape(id))}, func(uri string) (err error) {
			if s, err = schemas.GetComputerSystem(c.api, uri); err == nil && s.ID != id {
				err = fmt.Errorf("%s is system %q", uri, s.ID)
			}
			return err
		})
	if err != nil {
		return nil, err
	}
	return s, nil
}

func (c *client) Power(ctx context.Context, systemID string) (bmc.PowerState, error) {
	s, err := c.systemByID(systemID)
	if err != nil {
		return "", err
	}
	return bmc.PowerState(s.PowerState), nil
}

func (c *client) SetPower(ctx context.Context, systemID string, action bmc.PowerAction) error {
	s, err := c.systemByID(systemID)
	if err != nil {
		return err
	}
	info, err := s.Reset(schemas.ResetType(action))
	if err != nil {
		return fmt.Errorf("bmc: reset %s: %w", action, err)
	}
	return c.followTask(ctx, info)
}

// SetBootOverride PATCHes the Boot object: the target, the enablement (a
// one-time override when the caller names none) and — only when asked for —
// the mode: firmware that serves no mode property rejects a PATCH naming it.
// A raw PATCH of exactly these properties, with the system's ETag as If-Match.
func (c *client) SetBootOverride(ctx context.Context, systemID string, o bmc.BootOverride) error {
	s, err := c.systemByID(systemID)
	if err != nil {
		return err
	}
	boot := map[string]any{
		"BootSourceOverrideTarget":  o.Target,
		"BootSourceOverrideEnabled": cmp.Or(o.Enabled, bmc.OverrideOnce),
	}
	if o.Mode != "" {
		boot["BootSourceOverrideMode"] = o.Mode
	}
	if err := c.patch(s.ODataID, map[string]any{"Boot": boot}); err != nil {
		return fmt.Errorf("bmc: boot override %s: %w", o.Target, err)
	}
	return nil
}

func (c *client) ResetManager(ctx context.Context, action bmc.PowerAction) error {
	m, err := c.manager()
	if err != nil {
		return err
	}
	if _, err := m.Reset(schemas.ResetType(action)); err != nil {
		return fmt.Errorf("bmc: manager reset %s: %w", action, err)
	}
	return nil
}

// parseResetTime reads the LastResetTime gofish leaves as a string. RFC3339 with
// optional fractional seconds is what the endpoints serve; anything else (or
// absence — the iBMC) is a zero time, i.e. observable not offered.
func parseResetTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// oemVendor reads the vendor from the Oem key of a resource — the iBMC stamps
// it there; empty when the endpoint doesn't. A block with more than one key
// names no single vendor, so it is empty too rather than a guess.
func oemVendor(raw json.RawMessage) string {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil || len(m) != 1 {
		return ""
	}
	for k := range m {
		return k
	}
	return ""
}

// compareIDs orders member ids the way a person would: numbers numerically,
// everything else as text.
func compareIDs(a, b string) int {
	an, aerr := strconv.Atoi(a)
	bn, berr := strconv.Atoi(b)
	if aerr == nil && berr == nil {
		return an - bn
	}
	return strings.Compare(a, b)
}
