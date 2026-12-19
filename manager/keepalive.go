package manager

import (
	"context"
	"net/http"
	"time"

	log "github.com/sirupsen/logrus"
)

const (
	// keepAliveInterval stays under the idle limits of both ends with room
	// for one failed round: the client closes a connection that carried no
	// request for 90 seconds, the enclave's shim after two minutes.
	keepAliveInterval = 30 * time.Second
	// keepAliveTimeout bounds one keep-alive request.
	keepAliveTimeout = 10 * time.Second
	// keepAlivePath is answered by the enclave's shim itself: it needs no
	// key and does not reach the model server.
	keepAlivePath = "/.well-known/tinfoil-certificate"
)

// startKeepAlive sends a small request through the enclave's client at every
// keepAliveInterval until shutdown. Proxied requests share that client's
// connections, so one stays open between them and a request after a quiet
// period does not wait for a new TCP and TLS handshake.
func (e *Enclave) startKeepAlive() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	e.stopKeepAlive = func() {
		cancel()
		<-done
	}
	go func() {
		defer close(done)
		ticker := time.NewTicker(keepAliveInterval)
		defer ticker.Stop()
		for {
			e.sendKeepAlive(ctx)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// sendKeepAlive sends nothing while the enclave has no valid verification:
// the client would verify the enclave again for the request, which is the
// refresh worker's to do.
func (e *Enclave) sendKeepAlive(ctx context.Context) {
	if !e.attestationValid(time.Now()) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, keepAliveTimeout)
	defer cancel()
	fields := log.Fields{"model": e.modelName, "enclave": e.host}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, "https://"+e.host+keepAlivePath, nil)
	if err != nil {
		log.WithFields(fields).Debugf("keep-alive request creation failed: %v", err)
		return
	}
	resp, err := e.client.RoundTrip(req)
	if err != nil {
		log.WithFields(fields).Debugf("keep-alive request failed: %v", err)
		return
	}
	resp.Body.Close()
}
