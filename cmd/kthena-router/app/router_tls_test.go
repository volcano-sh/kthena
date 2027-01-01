/*
Copyright The Volcano Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	webhookcert "github.com/volcano-sh/kthena/pkg/webhook/cert"
)

func TestTLSListenerServesRenewedCertificate(t *testing.T) {
	const serverName = "router.example.com"
	certFile, keyFile := filepath.Join(t.TempDir(), "tls.crt"), filepath.Join(t.TempDir(), "tls.key")
	// issue replaces the files and returns roots that trust only the new certificate.
	issue := func() *x509.CertPool {
		bundle, err := webhookcert.GenerateSelfSignedCertificate([]string{serverName})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(certFile, bundle.CertPEM, 0o600))
		require.NoError(t, os.WriteFile(keyFile, bundle.KeyPEM, 0o600))
		roots := x509.NewCertPool()
		require.True(t, roots.AppendCertsFromPEM(bundle.CAPEM))
		return roots
	}
	addr := fmt.Sprintf("127.0.0.1:%d", freeTCPPorts(t, 1)[0])
	// protocol returns what a new connection negotiates, or "" if it fails.
	protocol := func(roots *x509.CertPool) string {
		conn, err := tls.Dial("tcp", addr, &tls.Config{RootCAs: roots, ServerName: serverName, NextProtos: []string{"h2", "http/1.1"}})
		if err != nil {
			return ""
		}
		defer conn.Close()
		return conn.ConnectionState().NegotiatedProtocol
	}

	roots := issue()
	var listeners, requests drainGroup
	ctx, cancel := context.WithCancel(context.Background())
	startListenerWithHandler(ctx, listenerConfig{
		addr:           addr,
		enableTLS:      true,
		tlsCertFile:    certFile,
		tlsKeyFile:     keyFile,
		drainTimeout:   time.Second,
		listeners:      &listeners,
		requests:       &requests,
		logShutdownErr: func(err error) { t.Errorf("shutdown failed: %v", err) },
		logListenErr:   func(err error) { t.Errorf("listen failed: %v", err) },
	}, http.NotFoundHandler())
	t.Cleanup(func() {
		cancel()
		listeners.closeAndWait()
	})
	require.Eventually(t, func() bool { return protocol(roots) != "" }, 10*time.Second, 20*time.Millisecond, "the listener must present the first certificate")

	roots = issue()
	require.Eventually(t, func() bool { return protocol(roots) != "" }, 30*time.Second, 100*time.Millisecond, "the running listener must present the renewed certificate")
	assert.Equal(t, "h2", protocol(roots), "the listener must keep offering HTTP/2")
}
