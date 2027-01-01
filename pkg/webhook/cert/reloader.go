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
	"crypto/tls"
	"fmt"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
)

// reloadInterval is how often the key pair files are read again.
const reloadInterval = 10 * time.Second

// keyPairReloader provides the TLS key pair stored in two files and follows
// changes of these files.
type keyPairReloader struct {
	certFile string
	keyFile  string
	// certPEM and keyPEM are the file contents that cert was parsed from. Only
	// reload uses them, and calls to reload never overlap.
	certPEM []byte
	keyPEM  []byte
	// cert is the last valid key pair. TLS handshakes read it concurrently.
	cert atomic.Pointer[tls.Certificate]
}

// newKeyPairReloader loads the key pair and fails if it is not valid.
func newKeyPairReloader(certFile, keyFile string) (*keyPairReloader, error) {
	r := &keyPairReloader{certFile: certFile, keyFile: keyFile}
	if err := r.reload(); err != nil {
		return nil, err
	}
	return r, nil
}

// reload reads both files and, if they changed, provides the new key pair. On an
// error, such as a certificate and a key that do not belong together, the
// previous key pair stays in use.
func (r *keyPairReloader) reload() error {
	certPEM, err := os.ReadFile(r.certFile)
	if err != nil {
		return fmt.Errorf("failed to read TLS certificate: %w", err)
	}
	keyPEM, err := os.ReadFile(r.keyFile)
	if err != nil {
		return fmt.Errorf("failed to read TLS private key: %w", err)
	}
	if r.cert.Load() != nil && bytes.Equal(certPEM, r.certPEM) && bytes.Equal(keyPEM, r.keyPEM) {
		return nil
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return fmt.Errorf("failed to load TLS key pair from %s and %s: %w", r.certFile, r.keyFile, err)
	}
	r.certPEM, r.keyPEM = certPEM, keyPEM
	r.cert.Store(&cert)
	klog.Infof("Loaded TLS certificate from %s", r.certFile)
	return nil
}

// run reloads the key pair periodically until stop is closed.
func (r *keyPairReloader) run(stop <-chan struct{}) {
	wait.Until(func() {
		if err := r.reload(); err != nil {
			klog.Errorf("Still serving the previous TLS certificate: %v", err)
		}
	}, reloadInterval, stop)
}

// getCertificate implements tls.Config.GetCertificate.
func (r *keyPairReloader) getCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return r.cert.Load(), nil
}

// ListenAndServeTLS is like server.ListenAndServeTLS, but follows changes of the
// two files while the server runs. New connections then use the new certificate,
// for example after cert-manager has renewed a mounted Secret. While the files
// are missing or not valid, the server keeps the previous certificate.
func ListenAndServeTLS(server *http.Server, certFile, keyFile string) error {
	reloader, err := newKeyPairReloader(certFile, keyFile)
	if err != nil {
		return err
	}
	if server.TLSConfig == nil {
		server.TLSConfig = &tls.Config{}
	}
	server.TLSConfig.GetCertificate = reloader.getCertificate

	stop := make(chan struct{})
	defer close(stop)
	go reloader.run(stop)

	return server.ListenAndServeTLS("", "")
}
