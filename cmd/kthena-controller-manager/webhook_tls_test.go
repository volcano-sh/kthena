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

package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	webhookcert "github.com/volcano-sh/kthena/pkg/webhook/cert"
)

func TestServeWebhookUsesRenewedCertificate(t *testing.T) {
	const serverName = "kthena-controller-manager-webhook.default.svc"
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

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())
	connects := func(roots *x509.CertPool) func() bool {
		return func() bool {
			conn, err := tls.Dial("tcp", addr, &tls.Config{RootCAs: roots, ServerName: serverName})
			if err != nil {
				return false
			}
			_ = conn.Close()
			return true
		}
	}

	roots := issue()
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		serveWebhook(ctx, &http.Server{Addr: addr, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12}}, certFile, keyFile)
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
	require.Eventually(t, connects(roots), 10*time.Second, 20*time.Millisecond, "the server must present the first certificate")

	roots = issue()
	require.Eventually(t, connects(roots), 30*time.Second, 100*time.Millisecond, "the running server must present the renewed certificate")
}
