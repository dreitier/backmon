package config

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// writeCAFile writes the certificate of a throwaway TLS test server as PEM file and returns its path
func writeCAFile(t *testing.T) string {
	t.Helper()

	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()

	path := filepath.Join(t.TempDir(), "ca.pem")
	content := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})

	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

func Test_parseEnvironmentSection_s3TLSCAFile(t *testing.T) {
	caFile := writeCAFile(t)

	env, err := parseS3Environment(t, "env:\n  s3:\n    endpoint: https://minio:9000\n    tls_ca_file: \""+caFile+"\"\n")
	if err != nil {
		t.Fatal(err)
	}

	if env.Client.TLSCAFile != caFile {
		t.Errorf("got tls_ca_file %q, want %q", env.Client.TLSCAFile, caFile)
	}
}

func Test_parseEnvironmentSection_s3WithoutTLSCAFile(t *testing.T) {
	env, err := parseS3Environment(t, "env:\n  s3:\n    endpoint: https://minio:9000\n")
	if err != nil {
		t.Fatal(err)
	}

	if env.Client.TLSCAFile != "" {
		t.Errorf("got tls_ca_file %q, want none", env.Client.TLSCAFile)
	}
}

func Test_parseEnvironmentSection_s3InvalidTLSCAFile_returnsError(t *testing.T) {
	noCertificate := filepath.Join(t.TempDir(), "empty.pem")
	if err := os.WriteFile(noCertificate, []byte("no certificate"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, caFile := range []string{filepath.Join(t.TempDir(), "missing.pem"), noCertificate} {
		_, err := parseS3Environment(t, "env:\n  s3:\n    tls_ca_file: \""+caFile+"\"\n")

		if err == nil {
			t.Errorf("tls_ca_file %q: expected an error", caFile)
		}
	}
}

func Test_parseEnvironmentSection_s3TLSCAFileAndSkipVerify_returnsError(t *testing.T) {
	caFile := writeCAFile(t)

	_, err := parseS3Environment(t, "env:\n  s3:\n    tls_skip_verify: true\n    tls_ca_file: \""+caFile+"\"\n")

	if err == nil {
		t.Error("expected an error for tls_ca_file together with tls_skip_verify")
	}
}
