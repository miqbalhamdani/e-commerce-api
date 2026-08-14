package tests

import (
	"fmt"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/escape/e-commerce-api/internal/testutil"
)

// TestMain does two things.
//
// First, it tears down the shared test containers after the last test in this
// binary. The Postgres, Redis and MinIO containers are started once per package
// and outlive individual tests (each test still gets its own database / logical
// redis db / bucket — see internal/testutil/shared.go), so t.Cleanup cannot own
// them.
//
// Second — and this is the one that is load-bearing for marketplace links — it
// installs a DENY-BY-DEFAULT http.RoundTripper. See the block below.
func TestMain(m *testing.M) {
	installDenyByDefaultTransport()
	code := m.Run()
	if failures := outboundViolations.list(); len(failures) > 0 {
		fmt.Fprintf(os.Stderr, "\nFORBIDDEN OUTBOUND HTTP REQUESTS (%d):\n", len(failures))
		for _, f := range failures {
			fmt.Fprintf(os.Stderr, "  %s\n", f)
		}
		fmt.Fprint(os.Stderr, "\nThe server must never dereference a tenant-supplied URL "+
			"(PRD §1.4, MKT-T06). If a legitimate new dependency needs an outbound host, "+
			"add it to allowedOutboundHosts in tests/main_test.go and say why in the "+
			"contract — do not widen the rule to make a link fetch pass.\n")
		if code == 0 {
			code = 1
		}
	}
	testutil.Shutdown()
	os.Exit(code)
}

// ---------------------------------------------------------------------------
// The deny-by-default RoundTripper — MKT-T06, layer 3
// ---------------------------------------------------------------------------
//
// MKT-T06 has three layers and each catches something the others cannot:
//
//	layer 1  tests/no_outbound_fetch_test.go — STATIC. Fails on the SYMBOL, so it
//	         catches the feature the day it is written rather than the day it is
//	         exercised.
//	layer 2  tests/marketplace_links_test.go — RUNTIME, and specific: a listener
//	         that fails at TCP ACCEPT, with links stored pointing at it.
//	layer 3  THIS — RUNTIME, and general. Layer 2 proves today's code; this is
//	         what makes the property survive. A future feature that fetches a
//	         stored URL from anywhere in the API, a worker, the exporter or the
//	         importer fails an EXISTING test rather than needing a new one.
//
// WHAT IS ALLOWED, and why the list is this short. Everything the suite
// legitimately talks to over HTTP is on loopback: the httptest servers (whose
// ports are assigned at run time, so they cannot be enumerated) and the MinIO
// container. The Stripe integration is a stub — billing.StubClient — and makes
// no network call at all, which is why no Stripe host appears here.
//
// LOOPBACK BEING ALLOWED IS NOT A HOLE IN MKT-T06, because layer 2 does not rely
// on this transport: its loopback listener asserts at accept, before any HTTP
// client is involved, and it ALSO registers its address here through
// registerForbiddenTarget, so a request to it is refused twice over. The hostile
// targets that are not loopback — 169.254.169.254, an internal hostname — are
// caught by the default deny.

var allowedOutboundHosts = map[string]bool{
	"127.0.0.1": true, // httptest servers, MinIO
	"localhost": true,
	"::1":       true,
	"0.0.0.0":   true,
}

// forbiddenTargets are addresses that must never be dialled even though they are
// on loopback. MKT-T06's listener registers itself here.
var forbiddenTargets sync.Map // host:port -> struct{}

// registerForbiddenTarget marks an address as one no code path may request.
func registerForbiddenTarget(hostport string) {
	forbiddenTargets.Store(hostport, struct{}{})
}

type violationLog struct {
	mu   sync.Mutex
	seen map[string]struct{}
}

var outboundViolations = &violationLog{seen: map[string]struct{}{}}

func (v *violationLog) record(entry string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.seen[entry] = struct{}{}
}

func (v *violationLog) list() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	out := make([]string, 0, len(v.seen))
	for entry := range v.seen {
		out = append(out, entry)
	}
	sort.Strings(out)
	return out
}

// count reports how many distinct violations have been recorded, so a test can
// assert on the guard itself.
func (v *violationLog) count() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.seen)
}

func (v *violationLog) forget(substring string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for entry := range v.seen {
		if strings.Contains(entry, substring) {
			delete(v.seen, entry)
		}
	}
}

type denyingTransport struct{ base http.RoundTripper }

func (t denyingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	host := r.URL.Hostname()
	addr := r.URL.Host
	if _, forbidden := forbiddenTargets.Load(addr); forbidden {
		return t.deny(r, "the address is a registered MKT-T06 tripwire")
	}
	// An explicit port on a tripwire host, requested without the port, still
	// counts: compare bare hosts too.
	if _, forbidden := forbiddenTargets.Load(host); forbidden {
		return t.deny(r, "the host is a registered MKT-T06 tripwire")
	}
	if !allowedOutboundHosts[host] {
		return t.deny(r, "the host is not in allowedOutboundHosts")
	}
	return t.base.RoundTrip(r)
}

func (t denyingTransport) deny(r *http.Request, why string) (*http.Response, error) {
	entry := fmt.Sprintf("%s %s://%s%s — %s", r.Method, r.URL.Scheme, r.URL.Host, r.URL.Path, why)
	outboundViolations.record(entry)
	return nil, fmt.Errorf("tests: outbound HTTP is denied by default: %s", entry)
}

func installDenyByDefaultTransport() {
	base := http.DefaultTransport
	guarded := denyingTransport{base: base}
	http.DefaultTransport = guarded
	http.DefaultClient = &http.Client{Transport: guarded}
	// Known gap, stated rather than papered over: an SDK that builds its own
	// http.Transport instead of reusing http.DefaultTransport is not routed through
	// this guard. The AWS SDK used by internal/blob is such a client, which is why
	// its MinIO host is not in the allowlist and does not need to be. That is
	// precisely why layer 1 — the STATIC test — exists: it fails on the symbol,
	// whichever transport the symbol would have used.
}
