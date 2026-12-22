// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package kernel

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStaleCheck(t *testing.T) {
	modules := t.TempDir()
	uname, err := exec.Command("uname", "-r").Output()
	require.NoError(t, err)
	running := strings.TrimSpace(string(uname))

	check := func() string {
		output, err := exec.Command("sh", "-c", strings.ReplaceAll(StaleCheck, "/lib/modules", modules)).Output() //nolint:gosec // the check, on a temp dir
		require.NoError(t, err)
		return strings.TrimSpace(string(output))
	}
	addModules := func(kernel string) {
		require.NoError(t, os.MkdirAll(filepath.Join(modules, kernel), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(modules, kernel, "modules.dep"), nil, 0o600))
	}

	// No modules at all, as on NixOS or a kernel with everything built in : nothing to check.
	assert.Empty(t, check())

	// Only the new kernel's modules are left, as after the update klavs' Orange Pi got.
	addModules("9.9.9-new")
	assert.Equal(t, running, check())

	addModules(running)
	assert.Empty(t, check())
}

func TestPendingUpdates(t *testing.T) {
	orig := rebootRequiredPkgs
	t.Cleanup(func() { rebootRequiredPkgs = orig })
	rebootRequiredPkgs = filepath.Join(t.TempDir(), "reboot-required.pkgs")

	assert.Empty(t, PendingUpdates())

	// Only kernel packages count : a libc update waiting for a reboot doesn't affect Kubernetes.
	require.NoError(t, os.WriteFile(rebootRequiredPkgs, []byte("libc6\nlinux-image-6.18.50-current-rockchip64\nlinux-base\n"), 0o600))
	assert.Equal(t, []string{"linux-image-6.18.50-current-rockchip64"}, PendingUpdates())
}

// node_ready asks the API server in kubelet.conf for the node named in the kubelet's certificate.
func TestNodeReadyFunc(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("needs curl")
	}
	dir := t.TempDir()
	ca, caKey := newCA(t)
	serverCert := issue(t, ca, caKey, &x509.Certificate{
		Subject: pkix.Name{CommonName: "kube-apiserver"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	clientCert := issue(t, ca, caKey, &x509.Certificate{
		Subject:     pkix.Name{CommonName: "system:node:node-a", Organization: []string{"system:nodes"}},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
	certFile, keyFile := writePEM(t, dir, "kubelet", clientCert)

	ready := "True"
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/nodes/node-a" {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprintf(w, "{\n  \"status\": {\n    \"conditions\": [\n      {\n        \"type\": \"Ready\",\n        \"status\": %q\n      }\n    ]\n  }\n}\n", ready)
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{serverCert}, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	t.Cleanup(server.Close)

	conf := filepath.Join(dir, "kubelet.conf")
	writeConf := func(caLine string) {
		require.NoError(t, os.WriteFile(conf, []byte("apiVersion: v1\nclusters:\n- cluster:\n    "+caLine+"\n    server: "+server.URL+
			"\n  name: default\nusers:\n- name: default\n  user:\n    client-certificate: "+certFile+"\n    client-key: "+keyFile+"\n"), 0o600))
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw})
	writeConf("certificate-authority-data: " + base64.StdEncoding.EncodeToString(caPEM))

	nodeReady := func() bool {
		script := strings.ReplaceAll(NodeReadyFunc, KubeletConf, conf) + "\nnode_ready"
		return exec.Command("sh", "-c", script).Run() == nil //nolint:gosec // the check, on a temp kubelet.conf
	}

	assert.True(t, nodeReady(), "Ready, named from the kubelet's certificate")
	ready = "False"
	assert.False(t, nodeReady(), "NotReady")

	ready = "True"
	caFile := filepath.Join(dir, "ca.crt")
	require.NoError(t, os.WriteFile(caFile, caPEM, 0o600))
	writeConf("certificate-authority: " + caFile)
	assert.True(t, nodeReady(), "the CA as a file")

	require.NoError(t, os.Remove(conf))
	assert.False(t, nodeReady(), "no kubelet.conf: no node")
}

func newCA(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "kubernetes"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	ca, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return ca, key
}

func issue(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, template *x509.Certificate) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template.SerialNumber = big.NewInt(time.Now().UnixNano())
	template.NotBefore, template.NotAfter = time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	template.KeyUsage = x509.KeyUsageDigitalSignature
	der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, caKey)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func writePEM(t *testing.T, dir, name string, cert tls.Certificate) (certFile, keyFile string) {
	t.Helper()
	key, ok := cert.PrivateKey.(*ecdsa.PrivateKey)
	require.True(t, ok)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	certFile, keyFile = filepath.Join(dir, name+".crt"), filepath.Join(dir, name+".key")
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}), 0o600))
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600))
	return certFile, keyFile
}
