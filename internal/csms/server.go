// SPDX-License-Identifier: MIT

// Package csms is the CSMS behind `ocppctl server`: a go-ocpp server that accepts
// stations, answers them from a model, streams what happens as events, and takes CALLs
// to send to its stations from a control socket.
package csms

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"maps"
	"math"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/otfabric/go-ocpp"
	"github.com/otfabric/go-ocpp/server"

	"github.com/otfabric/ocppctl/internal/conn"
	"github.com/otfabric/ocppctl/internal/errs"
	"github.com/otfabric/ocppctl/internal/ocppx"
	"github.com/otfabric/ocppctl/internal/types"
)

// ControlSocketEnv names the control socket when --control-socket is not given.
const ControlSocketEnv = "OCPPCTL_CONTROL_SOCKET"

// DefaultControlSocket is the control socket of `server start` and the one `server call`
// and `server stations` connect to: in the current directory, so that the commands find
// each other when run from the same directory.
const DefaultControlSocket = "ocppctl.sock"

// StartConfig configures `server start`.
type StartConfig struct {
	Listen               string   `flag:"listen" env:"OCPPCTL_LISTEN" desc:"Address to listen on, host:port"`
	Path                 string   `flag:"path" env:"OCPPCTL_PATH" desc:"URL path prefix; stations connect to <path><identity>"`
	Versions             []string `flag:"ocpp-version" env:"OCPPCTL_OCPP_VERSION" desc:"OCPP versions to accept: 2.1, 2.0.1, 1.6"`
	Config               string   `flag:"config" env:"OCPPCTL_CONFIG" desc:"CSMS model file, YAML or JSON (default: the built-in model, see server generate-config)"`
	PasswordsFile        string   `flag:"passwords-file" env:"OCPPCTL_PASSWORDS_FILE" desc:"File of identity:password lines: HTTP Basic passwords of the stations (security profiles 1 and 2)"`
	NoAuth               bool     `flag:"no-auth" env:"OCPPCTL_NO_AUTH" desc:"Accept every station without authentication (security profile 0)"`
	TLSCert              string   `flag:"tls-cert" env:"OCPPCTL_TLS_CERT" desc:"PEM file of the server certificate: listen with TLS (wss://)"`
	TLSKey               string   `flag:"tls-key" env:"OCPPCTL_TLS_KEY" desc:"PEM file of the server certificate's private key"`
	TLSClientCA          string   `flag:"tls-client-ca" env:"OCPPCTL_TLS_CLIENT_CA" desc:"PEM file of the CAs of station client certificates (security profile 3: identity = certificate CN)"`
	InsecureTransport    bool     `flag:"insecure-transport" env:"OCPPCTL_INSECURE_TRANSPORT" desc:"Allow listening without TLS (ws://, security profiles 0 and 1): no encryption"`
	ControlSocket        string   `flag:"control-socket" env:"OCPPCTL_CONTROL_SOCKET" desc:"Unix socket that server call and server stations use; empty disables it"`
	MaxStations          int      `flag:"max-stations" env:"OCPPCTL_MAX_STATIONS" desc:"Most connections at once, from accept to the end of the session; more are closed at once (0: go-ocpp's default, 10000)"`
	MaxStationsPerSource int      `flag:"max-stations-per-source" env:"OCPPCTL_MAX_STATIONS_PER_SOURCE" desc:"Most of --max-stations from one source address (an IPv6 /64), below --max-stations unless it is 1 (0: 1 for 1 or 2 stations, otherwise an eighth, at least 2)"`
	PingInterval         string   `flag:"ping-interval" env:"OCPPCTL_PING_INTERVAL" desc:"Send a WebSocket ping to every station at this interval, and drop it when the pong is late (0: no pings)"`
	RateLimit            float64  `flag:"rate-limit" env:"OCPPCTL_RATE_LIMIT" desc:"Handle at most this many messages a second per station, up to 1000000; more wait (0: no limit)"`
	RateBurst            int      `flag:"rate-burst" env:"OCPPCTL_RATE_BURST" desc:"Burst of --rate-limit (default: the rate, rounded up)"`
	Allow                []string `flag:"allow" env:"OCPPCTL_ALLOW" desc:"Accept connections only from these addresses or CIDR prefixes (default: any); an --allow that names none is refused"`
	Duration             string   `flag:"duration" env:"OCPPCTL_DURATION" desc:"Stop after this long, such as 10m (default: run until interrupted)"`
	OutputFormat         string   `flag:"format" env:"OCPPCTL_FORMAT" desc:"Output format of the events: text, json (JSON Lines) or table"`
	Debug                bool     `flag:"-"`
	// AllowGiven tells that --allow was given, even with no entry (`--allow ""`).
	AllowGiven bool `flag:"-"`
}

// NewStartConfig returns the defaults.
func NewStartConfig() StartConfig {
	return StartConfig{
		Listen: ":9000", Path: "/", Versions: append([]string(nil), ocppx.DefaultVersions...),
		ControlSocket: DefaultControlSocket, PingInterval: "0", OutputFormat: "text",
	}
}

// plan is a checked StartConfig.
type plan struct {
	model     *Model
	versions  []ocpp.Version
	prefix    string
	tls       *tls.Config
	passwords map[string]string
	certAuth  bool
	allow     []netip.Prefix
	ping      time.Duration
	duration  time.Duration
	rate      float64 // 0: no limit
	burst     int
	// total and share bound the connections, in all and of one source (admit.go).
	total, share int
}

// limits returns the total of the connections and the share of one source, as go-ocpp's
// WithMaxStations and WithMaxStationsPerSource have them: total is go-ocpp's default when
// zero; share, when zero, 1 with a total of 1 or 2, and otherwise an eighth of the total,
// at least 2 and below it. A share given is below the total, or 1 with a total of 1.
func limits(total, share int) (int, int, error) {
	if total == 0 {
		total = server.DefaultMaxStations
	}
	if share == 0 {
		share = 1
		if total >= 3 {
			share = min(total-1, max(2, total/8))
		}
	}
	if share >= total && (total > 1 || share > 1) {
		return 0, 0, errs.InvalidInput(errs.CodeInvalidInput,
			fmt.Sprintf("--max-stations-per-source %d: give less than --max-stations (%d), or 1 when it is 1", share, total), nil)
	}
	return total, share, nil
}

// MaxRateLimit is the largest --rate-limit, in messages a second per station. Its default
// burst, the rate rounded up, fits an int on every platform.
const MaxRateLimit = 1_000_000

// Check validates the configuration of `server start`, the model included, and reports
// every problem of the model at once.
func Check(cfg *StartConfig) error {
	_, err := cfg.plan()
	return err
}

func invalid(format string, args ...any) error {
	return errs.InvalidInput(errs.CodeInvalidFlagCombination, fmt.Sprintf(format, args...), nil)
}

func (cfg *StartConfig) plan() (*plan, error) {
	p := &plan{}
	var err error
	if p.versions, err = ocppx.ParseVersions(cfg.Versions); err != nil {
		return nil, errs.InvalidInput(errs.CodeInvalidInput, err.Error(), err)
	}
	if cfg.Config == "" {
		p.model = Default()
		if err := p.model.Validate(p.versions); err != nil {
			return nil, errs.Internal(err)
		}
	} else if p.model, err = Load(cfg.Config, p.versions); err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
			return nil, errs.InvalidInput(errs.CodeInputFileOpenFailed, fmt.Sprintf("--config: %v", err), err)
		}
		return nil, errs.InvalidInput(errs.CodeInvalidConfig, fmt.Sprintf("invalid model: %v", err), err)
	}
	p.prefix = "/" + strings.Trim(strings.TrimSpace(cfg.Path), "/") + "/"
	if p.prefix == "//" {
		p.prefix = "/"
	}
	if _, _, err := net.SplitHostPort(cfg.Listen); err != nil {
		return nil, errs.InvalidInput(errs.CodeInvalidInput, fmt.Sprintf("invalid --listen %q: want host:port, such as :9000", cfg.Listen), err)
	}
	if p.tls, err = serverTLS(cfg); err != nil {
		return nil, err
	}
	if p.tls == nil && !cfg.InsecureTransport {
		return nil, invalid("listening without TLS (ws://) exposes everything, passwords included: give --tls-cert and --tls-key, or --insecure-transport on a closed network")
	}
	p.passwords = p.model.Passwords()
	if cfg.PasswordsFile != "" {
		file, err := readPasswords(cfg.PasswordsFile)
		if err != nil {
			return nil, err
		}
		maps.Copy(p.passwords, file)
	}
	p.certAuth = cfg.TLSClientCA != ""
	if p.certAuth && len(p.passwords) > 0 {
		// Profiles 2 and 3 side by side: a certificate is verified when one is sent.
		p.tls.ClientAuth = tls.VerifyClientCertIfGiven
	}
	switch {
	case cfg.NoAuth && (len(p.passwords) > 0 || p.certAuth):
		return nil, invalid("--no-auth contradicts the passwords and client CA given")
	case !cfg.NoAuth && len(p.passwords) == 0 && !p.certAuth:
		return nil, invalid("no station authentication: give passwords (model stations or --passwords-file), --tls-client-ca, or --no-auth to accept every station")
	}
	if p.allow, err = parseAllow(cfg.Allow); err != nil {
		return nil, err
	}
	// An --allow given empty (an unset shell variable, OCPPCTL_ALLOW=,) is not "any".
	if (cfg.AllowGiven || len(cfg.Allow) > 0) && len(p.allow) == 0 {
		return nil, errs.InvalidInput(errs.CodeInvalidInput, "--allow names no address: give addresses or CIDR prefixes, or leave --allow out to accept any", nil)
	}
	if p.ping, err = duration("--ping-interval", cfg.PingInterval); err != nil {
		return nil, err
	}
	if p.duration, err = duration("--duration", cfg.Duration); err != nil {
		return nil, err
	}
	if cfg.MaxStations < 0 || cfg.MaxStationsPerSource < 0 || cfg.RateLimit < 0 || cfg.RateBurst < 0 {
		return nil, errs.InvalidInput(errs.CodeInvalidInput, "--max-stations, --max-stations-per-source, --rate-limit and --rate-burst must not be negative", nil)
	}
	if p.total, p.share, err = limits(cfg.MaxStations, cfg.MaxStationsPerSource); err != nil {
		return nil, err
	}
	// NaN fails every comparison: it is refused here, not taken for "no limit".
	if !(cfg.RateLimit <= MaxRateLimit) {
		return nil, errs.InvalidInput(errs.CodeInvalidInput,
			fmt.Sprintf("invalid --rate-limit %v: want a number of messages a second from 0 (no limit) to %d", cfg.RateLimit, MaxRateLimit), nil)
	}
	if p.rate, p.burst = cfg.RateLimit, cfg.RateBurst; p.rate > 0 && p.burst == 0 {
		p.burst = int(math.Ceil(p.rate))
	}
	return p, nil
}

// duration parses an optional duration: empty or 0 is none.
func duration(flag, s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, errs.InvalidInput(errs.CodeInvalidInput, fmt.Sprintf("invalid %s %q: want a duration such as 30s", flag, s), err)
	}
	return d, nil
}

// readPasswords reads identity:password lines; blank lines and # comments are skipped.
func readPasswords(path string) (map[string]string, error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, errs.InvalidInput(errs.CodeInputFileOpenFailed, fmt.Sprintf("--passwords-file: %v", err), err)
	}
	defer func() { _ = f.Close() }()
	return parsePasswords(f, path)
}

// maxPasswordLine bounds one line of a passwords file.
const maxPasswordLine = 64 << 10

// parsePasswords reads the identity:password lines of the passwords file name. A UTF-8
// byte order mark, as some editors write, is not part of the first identity. No error
// echoes a line: it may hold a password.
func parsePasswords(r io.Reader, name string) (map[string]string, error) {
	out := map[string]string{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 4<<10), maxPasswordLine)
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimRight(sc.Text(), "\r")
		if n == 1 {
			line = strings.TrimPrefix(line, "\uFEFF")
		}
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		id, pw, ok := strings.Cut(line, ":")
		id = strings.TrimSpace(id)
		if !ok || id == "" || pw == "" {
			return nil, errs.InvalidInput(errs.CodeInputDecodeFailed, fmt.Sprintf("--passwords-file %s line %d: want identity:password", name, n), nil)
		}
		out[id] = pw
	}
	if err := sc.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return nil, errs.InvalidInput(errs.CodeInputDecodeFailed,
				fmt.Sprintf("--passwords-file %s line %d: longer than %d bytes", name, n+1, maxPasswordLine), err)
		}
		return nil, errs.InvalidInput(errs.CodeInputFileOpenFailed, fmt.Sprintf("--passwords-file: %v", err), err)
	}
	return out, nil
}

func serverTLS(cfg *StartConfig) (*tls.Config, error) {
	if (cfg.TLSCert == "") != (cfg.TLSKey == "") {
		return nil, invalid("--tls-cert and --tls-key go together")
	}
	if cfg.TLSCert == "" {
		if cfg.TLSClientCA != "" {
			return nil, invalid("--tls-client-ca needs --tls-cert and --tls-key")
		}
		return nil, nil
	}
	pair, err := tls.LoadX509KeyPair(cfg.TLSCert, cfg.TLSKey)
	if err != nil {
		return nil, errs.InvalidInput(errs.CodeInputDecodeFailed, fmt.Sprintf("--tls-cert/--tls-key: %v", err), err)
	}
	out := &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}}
	if cfg.TLSClientCA != "" {
		pem, err := os.ReadFile(cfg.TLSClientCA)
		if err != nil {
			return nil, errs.InvalidInput(errs.CodeInputFileOpenFailed, fmt.Sprintf("--tls-client-ca: %v", err), err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errs.InvalidInput(errs.CodeInputDecodeFailed, fmt.Sprintf("--tls-client-ca %s: no PEM certificate in it", cfg.TLSClientCA), nil)
		}
		out.ClientCAs = pool
		out.ClientAuth = tls.RequireAndVerifyClientCert
	}
	return out, nil
}

func parseAllow(list []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, s := range list {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if p, err := netip.ParsePrefix(s); err == nil {
			out = append(out, p.Masked())
			continue
		}
		addr, err := netip.ParseAddr(s)
		if err != nil {
			return nil, errs.InvalidInput(errs.CodeInvalidInput, fmt.Sprintf("invalid --allow %q: use an address or a CIDR prefix", s), err)
		}
		out = append(out, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return out, nil
}

// CSMS is a running `server start`.
type CSMS struct {
	plan *plan
	srv  *server.Server
	out  *output

	// pending holds the extensions negotiated by handshakes, by remote address, until the
	// session of the connection starts; sessions holds what is known of running sessions.
	mu       sync.Mutex
	pending  map[string]string
	sessions map[*server.Session]bool // compression
	// upgraded holds the admitted connection of an upgraded request, by remote address,
	// until its session starts; conns the one of each session, and current the one of the
	// session of each identity, so that a replaced session's end is bounded.
	upgraded map[string]*admitted
	conns    map[*server.Session]*admitted
	current  map[string]*admitted

	// active counts the requests in ServeHTTP, a station's session included: Run waits
	// for them, so that no event is emitted after it returns. stopped is set under mu
	// before that wait: no request is added to active after it.
	active  sync.WaitGroup
	stopped bool

	callTimeout time.Duration
}

// Run serves stations as cfg says until ctx ends or the duration of cfg has passed. The
// events go to emit, from one goroutine of their own (output.go); with debug, frames and
// the library's log go to stderr. ready, when not nil, is called once listening. Once ctx
// has ended, Run returns within outputDrainBound of it, and warnBound, or once the
// sessions have ended within go-ocpp's bounds of Shutdown and of the closing handshake;
// emit is not called once it has returned, but for an event whose write was then in
// progress, and the events it could not write are counted on stderr.
func Run(ctx context.Context, cfg *StartConfig, emit func(types.ServerEvent), stderr io.Writer, ready func(addr net.Addr)) error {
	p, err := cfg.plan()
	if err != nil {
		return err
	}
	c := &CSMS{plan: p, pending: map[string]string{}, sessions: map[*server.Session]bool{}, callTimeout: 30 * time.Second,
		upgraded: map[string]*admitted{}, conns: map[*server.Session]*admitted{}, current: map[string]*admitted{}}
	if c.out, err = newOutput(emit); err != nil {
		return errs.Internal(err)
	}
	if c.srv, err = server.New(c.options(cfg, stderr)...); err != nil {
		return errs.InvalidInput(errs.CodeInvalidConfig, err.Error(), err)
	}

	ln, err := listen("tcp", cfg.Listen)
	if err != nil {
		return errs.New(errs.KindTransport, errs.CodeListenFailed, fmt.Sprintf("cannot listen on %s: %v", cfg.Listen, err), err)
	}
	adm := c.admission(ln, cfg, stderr)
	ln = adm
	var ctl *control
	if cfg.ControlSocket != "" {
		if ctl, err = listenControl(cfg.ControlSocket, c); err != nil {
			_ = ln.Close()
			return err
		}
		if w := sharedDir(cfg.ControlSocket); w != "" && stderr != nil {
			_, _ = fmt.Fprintln(stderr, w)
		}
	}
	if p.duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, p.duration)
		defer cancel()
	}

	// IdleTimeout, as go-ocpp's own server has it: a connection that was not upgraded (a
	// refused request) does not stay open waiting for another request.
	hs := &http.Server{Handler: c, ReadHeaderTimeout: server.DefaultHandshakeTimeout, IdleTimeout: server.DefaultHandshakeTimeout,
		ErrorLog: newErrorLog(cfg.Debug, stderr), ConnContext: connContext}
	go c.out.run()
	served := make(chan error, 1)
	go func() { served <- hs.Serve(ln) }()
	if ctl != nil {
		go ctl.serve(ctx)
	}

	ev := types.NewServerEvent("listening")
	ev.Address = ln.Addr().String()
	for _, v := range p.versions {
		ev.Versions = append(ev.Versions, v.String())
	}
	if ctl != nil {
		ev.ControlSocket = cfg.ControlSocket
	}
	c.out.offer(classStation, localSource, ev.Event, ev)
	if ready != nil {
		ready(ln.Addr())
	}

	var serveErr error
	select {
	case serveErr = <-served:
	case <-ctx.Done():
	}
	stopStart := time.Now()
	c.out.offer(classStation, localSource, "stopping", types.NewServerEvent("stopping"))
	if ctl != nil {
		ctl.close()
	}
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = c.srv.Shutdown(sctx)
	_ = hs.Shutdown(sctx)
	// From here no station event waits for the output: one that finds its share full is
	// dropped and counted.
	c.out.endWaits()
	// Shutdown returns at its deadline while sessions are still closing; each ends within
	// go-ocpp's bound of the closing handshake, and its disconnected event is queued before
	// Run returns.
	c.mu.Lock()
	c.stopped = true
	c.mu.Unlock()
	c.active.Wait()
	drain := max(time.Until(stopStart.Add(outputDrainBound)), minDrain)
	if unwritten, unreported := c.out.close(drain); unwritten+unreported > 0 {
		warn(stderr, fmt.Sprintf("ocppctl: the output did not take %d events within %s of the stop; they and %d dropped events not yet reported are not written\n",
			unwritten, outputDrainBound, unreported))
	}
	if n := adm.cut.Load(); n > 0 {
		warn(stderr, fmt.Sprintf("ocppctl: %d replaced sessions did not end within %s of their replacement; their connections were closed\n", n, replacedDrain))
	}
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		return errs.New(errs.KindTransport, errs.CodeListenFailed, fmt.Sprintf("server stopped: %v", serveErr), serveErr)
	}
	return nil
}

// listen opens the listener of Run.
var listen = net.Listen

// warnBound bounds the write of warn.
var warnBound = time.Second

// warn writes msg to w, waiting at most warnBound: w may be held up as the output is.
func warn(w io.Writer, msg string) {
	if w == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.WriteString(w, msg)
	}()
	t := time.NewTimer(warnBound)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
	}
}

// newErrorLog is the log of the HTTP server (failed TLS handshakes, for one): shown with
// --debug only.
func newErrorLog(debug bool, stderr io.Writer) *log.Logger {
	if debug && stderr != nil {
		return log.New(stderr, "http: ", log.LstdFlags)
	}
	return log.New(io.Discard, "", 0)
}

func (c *CSMS) options(cfg *StartConfig, stderr io.Writer) []server.Option {
	p := c.plan
	a := newAnswerer(p.model, c.stationEvent)
	var opts []server.Option
	for _, v := range p.versions {
		opts = append(opts, server.WithHandler(v, dispatcher{a: a, v: v}))
	}
	if cfg.NoAuth {
		opts = append(opts, server.WithoutAuthentication())
	} else {
		var auths []server.Authenticator
		if p.certAuth {
			auths = append(auths, server.CertificateAuth())
		}
		if len(p.passwords) > 0 {
			pw := p.passwords
			auths = append(auths, server.BasicAuth(func(_ context.Context, id string) (string, bool) {
				s, ok := pw[id]
				return s, ok
			}))
		}
		opts = append(opts, server.WithAuthenticator(c.reporting(server.AnyOf(auths...))))
	}
	// The limits of the admission, so that go-ocpp's own count admits what it admits.
	opts = append(opts, server.WithMaxStations(p.total), server.WithMaxStationsPerSource(p.share))
	if p.ping > 0 {
		opts = append(opts, server.WithPingInterval(p.ping))
	}
	if p.rate > 0 {
		opts = append(opts, server.WithIncomingRateLimit(p.rate, p.burst))
	}
	// CALLs from the control socket carry their own deadline.
	opts = append(opts, server.WithResponseTimeout(maxCallTimeout))
	opts = append(opts, server.WithSessionHandler(c.connected, c.disconnected))
	if cfg.Debug && stderr != nil {
		opts = append(opts,
			server.WithLogger(slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))),
			server.WithFrameObserver(conn.Trace(stderr)))
	}
	return opts
}

// stationEvent queues an event of the station at remote: past the share of its source it
// waits for that source's own events until ctx ends (station events, output.go).
func (c *CSMS) stationEvent(ctx context.Context, remote string, ev types.ServerEvent) {
	c.out.post(ctx, classStation, sourceOf(remote), ev.Event, ev)
}

// peerRemote returns the remote address of a peer of the server.
func peerRemote(p ocpp.Peer) string {
	if s, ok := p.(interface{ RemoteAddr() string }); ok {
		return s.RemoteAddr()
	}
	return ""
}

// reporting wraps an authenticator to report refusals as events. Credentials are never
// reported. A report never waits for the output (output.go, classAuth).
func (c *CSMS) reporting(a server.Authenticator) server.Authenticator {
	return server.AuthenticatorFunc(func(ctx context.Context, r server.ConnectRequest) error {
		err := a.Authenticate(ctx, r)
		if err != nil {
			ev := types.NewServerEvent("refused")
			ev.Identity, ev.Remote = r.StationID, r.RemoteAddr
			reason := "authentication failed"
			switch {
			case errors.Is(err, server.ErrUnknownStation):
				reason, ev.Reason = "unknown station identity", "unknown station identity (HTTP 404)"
			case !r.HasBasicAuth && (r.TLS == nil || len(r.TLS.PeerCertificates) == 0):
				reason, ev.Reason = "no credentials", "no credentials (HTTP 401)"
			default:
				ev.Reason = "authentication failed (HTTP 401)"
			}
			c.out.offer(classAuth, sourceOf(r.RemoteAddr), reason, ev)
		}
		return err
	})
}

// maxReasonPath bounds the path a refused event repeats.
const maxReasonPath = 200

// reasonPath returns path as a refused event shows it: past maxReasonPath bytes it is cut,
// and says so.
func reasonPath(path string) string {
	if len(path) <= maxReasonPath {
		return path
	}
	return path[:maxReasonPath] + "... (cut, " + strconv.Itoa(len(path)) + " bytes)"
}

// refused reports a request the server answers itself. The report never waits for the
// output (output.go, classRefused).
func (c *CSMS) refused(r *http.Request, why, reason string) {
	c.refusedConn(r.RemoteAddr, why, reason)
}

// refusedConn reports a connection from remote refused before it was read.
func (c *CSMS) refusedConn(remote, why, reason string) {
	ev := types.NewServerEvent("refused")
	ev.Remote, ev.Reason = remote, reason
	c.out.offer(classRefused, sourceOf(remote), why, ev)
}

// admission is ln with the admission of `server start` (admit.go): --allow, the TLS
// handshake, and the count of the connections, in all and of each source.
func (c *CSMS) admission(ln net.Listener, cfg *StartConfig, stderr io.Writer) *admission {
	allow := c.plan.allow
	var debug *log.Logger
	if cfg.Debug && stderr != nil {
		debug = log.New(stderr, "http: ", log.LstdFlags)
	}
	return newAdmission(ln, c.plan.tls, c.plan.total, c.plan.share,
		func(remote string) bool { return len(allow) == 0 || allowed(allow, remote) }, c.refusedConn, debug,
		func(msg string) { warn(stderr, msg) })
}

// ServeHTTP checks the path, records the negotiated extensions and hands the connection
// to the go-ocpp server (--allow is checked at accept, admit.go). Once Run has stopped serving, a request is
// refused with HTTP 503.
func (c *CSMS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// A request this handler answers itself is not read any further: its answer asks for
	// the connection to be closed, and net/http would first read up to 256 KiB of the body
	// the request announced, without a deadline. A request handed to go-ocpp is go-ocpp's,
	// which does the same for the requests it does not upgrade.
	handed := false
	defer func() {
		if !handed {
			_ = http.NewResponseController(w).SetReadDeadline(time.Now())
		}
	}()
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		refuse(w, "shutting down", http.StatusServiceUnavailable)
		return
	}
	c.active.Add(1)
	c.mu.Unlock()
	defer c.active.Done()
	rest, ok := strings.CutPrefix(r.URL.EscapedPath(), c.plan.prefix)
	if !ok || rest == "" || strings.Contains(rest, "/") {
		c.refused(r, "not found", "path "+reasonPath(r.URL.EscapedPath())+" is not "+c.plan.prefix+"<identity> (HTTP 404)")
		refuse(w, "not found: connect to "+c.plan.prefix+"<identity>", http.StatusNotFound)
		return
	}
	ac := admittedOf(r.Context())
	rw := &recordingWriter{ResponseWriter: w, onUpgrade: func(h http.Header) {
		c.mu.Lock()
		c.pending[r.RemoteAddr] = h.Get("Sec-WebSocket-Extensions")
		if ac != nil {
			c.upgraded[r.RemoteAddr] = ac
		}
		c.mu.Unlock()
	}}
	defer func() {
		c.mu.Lock()
		delete(c.pending, r.RemoteAddr)
		if c.upgraded[r.RemoteAddr] == ac {
			delete(c.upgraded, r.RemoteAddr)
		}
		c.mu.Unlock()
	}()
	handed = true
	// The connection keeps its place in the admission until the go-ocpp server is done
	// with it, its session included.
	if ac != nil {
		ac.handOver()
		defer ac.done()
	}
	c.srv.ServeHTTP(rw, r)
}

// refuse answers a request that is not upgraded and closes its connection, as go-ocpp
// does with the refusals of its own: a refused peer has nothing more to ask on it.
func refuse(w http.ResponseWriter, msg string, status int) {
	w.Header().Set("Connection", "close")
	http.Error(w, msg, status)
}

func allowed(list []netip.Prefix, remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	for _, p := range list {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

func (c *CSMS) connected(s *server.Session) {
	c.mu.Lock()
	compressed := strings.Contains(c.pending[s.RemoteAddr()], "permessage-deflate")
	c.sessions[s] = compressed
	// A session of the same identity is replaced: its end is bounded.
	ac := c.upgraded[s.RemoteAddr()]
	delete(c.upgraded, s.RemoteAddr())
	old := c.current[s.ID()]
	if ac != nil {
		c.conns[s], c.current[s.ID()] = ac, ac
	}
	c.mu.Unlock()
	if old != nil && old != ac {
		old.replaced()
	}
	ev := types.NewServerEvent("connected")
	ev.Identity, ev.Version, ev.Remote, ev.SessionID = s.ID(), s.Version().String(), s.RemoteAddr(), s.SessionID()
	ev.TLS, ev.Compression = new(s.TLS() != nil), &compressed
	c.stationEvent(context.Background(), s.RemoteAddr(), ev)
}

func (c *CSMS) disconnected(s *server.Session, err error) {
	c.mu.Lock()
	delete(c.sessions, s)
	if ac := c.conns[s]; ac != nil {
		delete(c.conns, s)
		if c.current[s.ID()] == ac {
			delete(c.current, s.ID())
		}
	}
	c.mu.Unlock()
	ev := types.NewServerEvent("disconnected")
	ev.Identity, ev.Version, ev.Remote, ev.SessionID = s.ID(), s.Version().String(), s.RemoteAddr(), s.SessionID()
	switch {
	case err == nil:
		ev.Reason = "closed by the server"
	case errors.Is(err, server.ErrReplaced):
		ev.Reason = "replaced by a new connection of the station"
	default:
		ev.Reason = err.Error()
	}
	c.stationEvent(context.Background(), s.RemoteAddr(), ev)
}

// Stations lists the connected stations.
func (c *CSMS) Stations() []types.StationInfo {
	out := []types.StationInfo{}
	for _, s := range c.srv.Stations() {
		c.mu.Lock()
		compressed := c.sessions[s]
		c.mu.Unlock()
		out = append(out, types.StationInfo{Identity: s.ID(), Version: s.Version().String(), Remote: s.RemoteAddr(),
			ConnectedAt: types.Millis(s.ConnectedAt()), TLS: s.TLS() != nil, Compression: compressed, SessionID: s.SessionID()})
	}
	return out
}

// recordingWriter passes the handshake through and reports the response headers of a
// WebSocket upgrade.
type recordingWriter struct {
	http.ResponseWriter
	onUpgrade func(http.Header)
}

func (w *recordingWriter) WriteHeader(code int) {
	if code == http.StatusSwitchingProtocols && w.onUpgrade != nil {
		w.onUpgrade(w.Header())
	}
	w.ResponseWriter.WriteHeader(code)
}

// Hijack implements http.Hijacker for the WebSocket upgrade.
func (w *recordingWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *recordingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
