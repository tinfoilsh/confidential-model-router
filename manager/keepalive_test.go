package manager

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/tinfoilsh/tinfoil-go"
)

// pipeListener hands a server the far ends of in-memory connections, so a
// real HTTP server and transport run on synctest's clock.
type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	close(l.closed)
	return nil
}

func (l *pipeListener) Addr() net.Addr {
	return &net.UnixAddr{Name: "pipe", Net: "unix"}
}

// pipeUpstream is an enclave's HTTP endpoint behind a transport that closes
// idle connections as the SDK's pinned transport does.
type pipeUpstream struct {
	transport  *http.Transport
	dials      atomic.Int64
	keepAlives atomic.Int64
}

func newPipeUpstream(t *testing.T) *pipeUpstream {
	t.Helper()
	upstream := &pipeUpstream{}
	listener := &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead && r.URL.Path == keepAlivePath {
			upstream.keepAlives.Add(1)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte("{}"))
	})}
	go server.Serve(listener)
	upstream.transport = &http.Transport{
		DialTLSContext: func(context.Context, string, string) (net.Conn, error) {
			near, far := net.Pipe()
			select {
			case listener.conns <- far:
			case <-listener.closed:
				return nil, net.ErrClosed
			}
			upstream.dials.Add(1)
			return near, nil
		},
		IdleConnTimeout: http.DefaultTransport.(*http.Transport).IdleConnTimeout,
	}
	t.Cleanup(func() {
		upstream.transport.CloseIdleConnections()
		server.Close()
	})
	return upstream
}

// servedClient is a verified client whose requests reach a test upstream.
type servedClient struct {
	*stubClient
	transport http.RoundTripper
}

func (c servedClient) RoundTrip(req *http.Request) (*http.Response, error) {
	return c.transport.RoundTrip(req)
}

// keepAliveEnclave adds an enclave as the refresh worker does, serving
// through upstream under a verification that expires at expiresAt.
func keepAliveEnclave(t *testing.T, upstream *pipeUpstream, expiresAt time.Time) *Enclave {
	t.Helper()
	model := &Model{Repo: renewalTestRepo, Enclaves: map[string]*Enclave{}, configuredHosts: map[string]verificationAttempt{renewalTestHost: {}}}
	em := &EnclaveManager{models: &sync.Map{}, refreshInterval: renewalTestRefresh, connect: func(context.Context, string, tinfoil.Trust) (enclaveClient, error) {
		return servedClient{&stubClient{verified: *testAttestation(expiresAt, time.Now(), "v1.0.0")}, upstream.transport}, nil
	}}
	em.models.Store(renewalTestModel, model)
	if err := em.addEnclave(renewalTestModel, renewalTestHost); err != nil {
		t.Fatal(err)
	}
	enclave := model.Enclaves[renewalTestHost]
	t.Cleanup(enclave.shutdown)
	// The first keep-alive request has been answered.
	synctest.Wait()
	return enclave
}

func proxyTestRequest(t *testing.T, enclave *Enclave) {
	t.Helper()
	recorder := httptest.NewRecorder()
	enclave.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("{}")))
	if recorder.Code != http.StatusOK {
		t.Fatalf("proxied request answered %d", recorder.Code)
	}
}

func TestKeepAliveHoldsTheRequestConnectionOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := newPipeUpstream(t)
		// Longer than the idle limit, and ending between two keep-alive rounds.
		quiet := 4*upstream.transport.IdleConnTimeout + keepAliveInterval/2
		enclave := keepAliveEnclave(t, upstream, time.Now().Add(2*attestationRenewalWindow))
		if dials := upstream.dials.Load(); dials != 1 {
			t.Fatalf("%d connections before the first request, want one that is already open", dials)
		}

		proxyTestRequest(t, enclave)
		time.Sleep(quiet)
		proxyTestRequest(t, enclave)
		if dials := upstream.dials.Load(); dials != 1 {
			t.Fatalf("requests around a quiet period used %d connections, want 1", dials)
		}
		if sent, want := upstream.keepAlives.Load(), int64(quiet/keepAliveInterval)+1; sent != want {
			t.Fatalf("%d keep-alive requests in %v, want %d", sent, quiet, want)
		}

		enclave.shutdown()
		sent := upstream.keepAlives.Load()
		time.Sleep(quiet)
		if after := upstream.keepAlives.Load(); after != sent {
			t.Fatalf("%d keep-alive requests after the enclave was removed", after-sent)
		}
		// Without keep-alive requests the same quiet period costs a connection.
		proxyTestRequest(t, enclave)
		if dials := upstream.dials.Load(); dials != 2 {
			t.Fatalf("%d connections after a quiet period without keep-alive, want 2", dials)
		}
	})
}

// The client verifies its enclave again for a request sent after the
// verification ended. A keep-alive request must not be that request.
func TestKeepAliveStopsWhenTheVerificationEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const validRounds = 3
		upstream := newPipeUpstream(t)
		keepAliveEnclave(t, upstream, time.Now().Add(validRounds*keepAliveInterval-time.Second))

		time.Sleep(2 * validRounds * keepAliveInterval)
		if sent := upstream.keepAlives.Load(); sent != validRounds {
			t.Fatalf("%d keep-alive requests, want only the %d sent under a valid verification", sent, validRounds)
		}
	})
}
