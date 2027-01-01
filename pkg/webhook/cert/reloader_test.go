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

package cert

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/klog/v2"
)

const testServerName = "webhook.default.svc"

func newTestKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	return key
}

// newTestKeyPair issues a self-signed certificate for key.
func newTestKeyPair(t *testing.T, key *ecdsa.PrivateKey) (certPEM, keyPEM []byte) {
	t.Helper()
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: serial,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{testServerName},
	}
	certDER, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

func writeTestFiles(t *testing.T, certFile, keyFile string, certPEM, keyPEM []byte) {
	t.Helper()
	require.NoError(t, os.WriteFile(certFile, certPEM, 0o600))
	require.NoError(t, os.WriteFile(keyFile, keyPEM, 0o600))
}

// servedPEM returns the certificate that a TLS handshake would get.
func servedPEM(t *testing.T, r *keyPairReloader) string {
	t.Helper()
	cert, err := r.getCertificate(nil)
	require.NoError(t, err)
	require.NotNil(t, cert)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}))
}

// captureLogs redirects klog to the returned buffer until the test ends.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	klog.LogToStderr(false)
	klog.SetOutput(&logs)
	t.Cleanup(func() {
		klog.SetOutput(os.Stderr)
		klog.LogToStderr(true)
	})
	return &logs
}

func TestKeyPairReloaderReload(t *testing.T) {
	oldKey := newTestKey(t)
	oldCertPEM, oldKeyPEM := newTestKeyPair(t, oldKey)
	newCertPEM, newKeyPEM := newTestKeyPair(t, newTestKey(t))
	sameKeyCertPEM, _ := newTestKeyPair(t, oldKey)

	tests := []struct {
		name string
		// certPEM and keyPEM replace the files; nil removes the file.
		certPEM []byte
		keyPEM  []byte
		want    []byte
		wantErr bool
	}{
		{name: "unchanged files", certPEM: oldCertPEM, keyPEM: oldKeyPEM, want: oldCertPEM},
		{name: "new certificate with a new key", certPEM: newCertPEM, keyPEM: newKeyPEM, want: newCertPEM},
		{name: "new certificate with the same key", certPEM: sameKeyCertPEM, keyPEM: oldKeyPEM, want: sameKeyCertPEM},
		{name: "only the certificate is updated", certPEM: newCertPEM, keyPEM: oldKeyPEM, want: oldCertPEM, wantErr: true},
		{name: "only the key is updated", certPEM: oldCertPEM, keyPEM: newKeyPEM, want: oldCertPEM, wantErr: true},
		{name: "truncated certificate", certPEM: newCertPEM[:len(newCertPEM)/2], keyPEM: newKeyPEM, want: oldCertPEM, wantErr: true},
		{name: "empty files", certPEM: []byte{}, keyPEM: []byte{}, want: oldCertPEM, wantErr: true},
		{name: "missing certificate", keyPEM: newKeyPEM, want: oldCertPEM, wantErr: true},
		{name: "missing key", certPEM: newCertPEM, want: oldCertPEM, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			certFile, keyFile := filepath.Join(t.TempDir(), "tls.crt"), filepath.Join(t.TempDir(), "tls.key")
			writeTestFiles(t, certFile, keyFile, oldCertPEM, oldKeyPEM)
			reloader, err := newKeyPairReloader(certFile, keyFile)
			require.NoError(t, err)

			writeTestFiles(t, certFile, keyFile, tt.certPEM, tt.keyPEM)
			if tt.certPEM == nil {
				require.NoError(t, os.Remove(certFile))
			}
			if tt.keyPEM == nil {
				require.NoError(t, os.Remove(keyFile))
			}
			err = reloader.reload()
			assert.Equal(t, tt.wantErr, err != nil, "reload error: %v", err)
			assert.Equal(t, string(tt.want), servedPEM(t, reloader))
			assert.Equal(t, tt.wantErr, reloader.reload() != nil, "files that are still not valid must be reported again")

			writeTestFiles(t, certFile, keyFile, newCertPEM, newKeyPEM)
			assert.NoError(t, reloader.reload())
			assert.Equal(t, string(newCertPEM), servedPEM(t, reloader), "a valid key pair must be used after any previous state")
		})
	}
}

func TestListenAndServeTLSRequiresValidFiles(t *testing.T) {
	certPEM, keyPEM := newTestKeyPair(t, newTestKey(t))
	_, otherKeyPEM := newTestKeyPair(t, newTestKey(t))

	tests := []struct {
		name    string
		certPEM []byte
		keyPEM  []byte
	}{
		{name: "empty files", certPEM: []byte{}, keyPEM: []byte{}},
		{name: "key of another certificate", certPEM: certPEM, keyPEM: otherKeyPEM},
		{name: "key instead of the certificate", certPEM: keyPEM, keyPEM: keyPEM},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			certFile, keyFile := filepath.Join(t.TempDir(), "tls.crt"), filepath.Join(t.TempDir(), "tls.key")
			writeTestFiles(t, certFile, keyFile, tt.certPEM, tt.keyPEM)
			assert.Error(t, ListenAndServeTLS(&http.Server{Addr: "127.0.0.1:0"}, certFile, keyFile))
		})
	}
	t.Run("missing files", func(t *testing.T) {
		err := ListenAndServeTLS(&http.Server{Addr: "127.0.0.1:0"}, filepath.Join(t.TempDir(), "tls.crt"), filepath.Join(t.TempDir(), "tls.key"))
		assert.ErrorIs(t, err, os.ErrNotExist)
	})
}

// TestKeyPairReloaderRun uses the fake clock of synctest, so it does not wait
// for the real interval. synctest also fails the test if run does not return.
func TestKeyPairReloaderRun(t *testing.T) {
	oldCertPEM, oldKeyPEM := newTestKeyPair(t, newTestKey(t))
	newCertPEM, newKeyPEM := newTestKeyPair(t, newTestKey(t))
	certFile, keyFile := filepath.Join(t.TempDir(), "tls.crt"), filepath.Join(t.TempDir(), "tls.key")

	logs := captureLogs(t)

	synctest.Test(t, func(t *testing.T) {
		writeTestFiles(t, certFile, keyFile, oldCertPEM, oldKeyPEM)
		reloader, err := newKeyPairReloader(certFile, keyFile)
		require.NoError(t, err)
		stop := make(chan struct{})
		defer close(stop)
		go reloader.run(stop)
		synctest.Wait()

		require.NoError(t, os.WriteFile(certFile, newCertPEM, 0o600))
		time.Sleep(reloadInterval)
		synctest.Wait()
		assert.Equal(t, string(oldCertPEM), servedPEM(t, reloader), "a certificate without its key must not be used")
		klog.Flush()
		assert.Contains(t, logs.String(), "Still serving the previous TLS certificate")

		require.NoError(t, os.WriteFile(keyFile, newKeyPEM, 0o600))
		time.Sleep(reloadInterval)
		synctest.Wait()
		assert.Equal(t, string(newCertPEM), servedPEM(t, reloader))
	})
}

// TestKeyPairReloaderConcurrentHandshakes replaces the files the way the kubelet
// updates a Secret volume, while clients keep connecting. Each client must get
// one of the two certificates together with its own key.
func TestKeyPairReloaderConcurrentHandshakes(t *testing.T) {
	captureLogs(t)
	dir := t.TempDir()
	roots := x509.NewCertPool()
	for _, version := range []string{"..v1", "..v2"} {
		certPEM, keyPEM := newTestKeyPair(t, newTestKey(t))
		require.True(t, roots.AppendCertsFromPEM(certPEM))
		require.NoError(t, os.Mkdir(filepath.Join(dir, version), 0o755))
		writeTestFiles(t, filepath.Join(dir, version, "tls.crt"), filepath.Join(dir, version, "tls.key"), certPEM, keyPEM)
	}
	mount := func(version string) error {
		if err := os.Symlink(version, filepath.Join(dir, "..data_tmp")); err != nil {
			return err
		}
		return os.Rename(filepath.Join(dir, "..data_tmp"), filepath.Join(dir, "..data"))
	}
	require.NoError(t, mount("..v1"))
	certFile, keyFile := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	require.NoError(t, os.Symlink(filepath.Join("..data", "tls.crt"), certFile))
	require.NoError(t, os.Symlink(filepath.Join("..data", "tls.key"), keyFile))

	reloader, err := newKeyPairReloader(certFile, keyFile)
	require.NoError(t, err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := &http.Server{TLSConfig: &tls.Config{GetCertificate: reloader.getCertificate}}
	go func() { _ = server.ServeTLS(listener, "", "") }()
	t.Cleanup(func() { _ = server.Close() })

	const clients, handshakes = 8, 50
	var (
		wg     sync.WaitGroup
		served sync.Map // serial numbers of the certificates that clients got
	)
	for range clients {
		wg.Go(func() {
			for range handshakes {
				conn, err := tls.Dial("tcp", listener.Addr().String(), &tls.Config{RootCAs: roots, ServerName: testServerName})
				if !assert.NoError(t, err) {
					return
				}
				served.Store(conn.ConnectionState().PeerCertificates[0].SerialNumber.String(), true)
				_ = conn.Close()
			}
		})
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	versions := []string{"..v2", "..v1"}
	for i := 0; ; i++ {
		select {
		case <-done:
			count := 0
			served.Range(func(_, _ any) bool {
				count++
				return true
			})
			assert.Equal(t, 2, count, "both certificates must have been served")
			return
		default:
			require.NoError(t, mount(versions[i%2]))
			require.NoError(t, reloader.reload())
		}
	}
}
