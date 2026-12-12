package provider

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
)

func TestS3Client_httpClient_defaultsToSdkClient(t *testing.T) {
	client, err := (&S3Client{}).httpClient()

	if err != nil || client != nil {
		t.Errorf("got client %v and error %v, want neither without proxy and tls_skip_verify", client, err)
	}
}

func TestS3Client_httpClient_rejectsInvalidProxy(t *testing.T) {
	for _, proxy := range []string{"://missing-scheme", "not a url", "http://"} {
		c := &S3Client{Proxy: proxy, Region: "eu-central-1", AccessKey: "key", SecretKey: "secret"}

		if _, err := c.httpClient(); err == nil {
			t.Errorf("proxy %q: expected an error from httpClient", proxy)
		}

		if _, err := getClient(c); err == nil {
			t.Errorf("proxy %q: expected an error from getClient", proxy)
		}
	}
}

// Requests to the S3 endpoint must be sent to the configured proxy instead of the endpoint itself
func TestS3Client_sendsRequestsThroughProxy(t *testing.T) {
	var mu sync.Mutex
	var proxiedHosts []string

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		proxiedHosts = append(proxiedHosts, r.URL.Host)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult><Buckets></Buckets></ListAllMyBucketsResult>`))
	}))
	defer proxy.Close()

	c := &S3Client{
		Proxy:          proxy.URL,
		Region:         "eu-central-1",
		AccessKey:      "key",
		SecretKey:      "secret",
		ForcePathStyle: true,
		// .invalid never resolves, so the request can only succeed through the proxy
		Endpoint: "http://s3.invalid",
	}

	client, err := getClient(c)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := client.ListBuckets(context.Background(), &s3.ListBucketsInput{}); err != nil {
		t.Fatalf("request through the proxy failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()

	if len(proxiedHosts) == 0 || proxiedHosts[0] != "s3.invalid" {
		t.Errorf("proxy saw requests for %v, want one for s3.invalid", proxiedHosts)
	}
}

// `tls_skip_verify` must keep working with the customized HTTP client
func TestS3Client_tlsSkipVerify_acceptsSelfSignedCertificate(t *testing.T) {
	endpoint := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult><Buckets></Buckets></ListAllMyBucketsResult>`))
	}))
	defer endpoint.Close()

	for _, skipVerify := range []bool{true, false} {
		c := &S3Client{
			TLSSkipVerify:  skipVerify,
			Region:         "eu-central-1",
			AccessKey:      "key",
			SecretKey:      "secret",
			ForcePathStyle: true,
			Endpoint:       endpoint.URL,
		}

		client, err := getClient(c)
		if err != nil {
			t.Fatal(err)
		}

		_, err = client.ListBuckets(context.Background(), &s3.ListBucketsInput{}, func(o *s3.Options) {
			o.RetryMaxAttempts = 1
		})

		if skipVerify && err != nil {
			t.Errorf("tls_skip_verify: request failed: %v", err)
		}

		if !skipVerify && err == nil {
			t.Error("expected the self-signed certificate to be rejected without tls_skip_verify")
		}
	}
}

// `tls_ca_file` makes the self-signed certificate of the endpoint trusted without disabling the verification
func TestS3Client_tlsCAFile_trustsSelfSignedCertificate(t *testing.T) {
	endpoint := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult><Buckets></Buckets></ListAllMyBucketsResult>`))
	}))
	defer endpoint.Close()

	for name, tc := range map[string]struct {
		certificate []byte
		success     bool
	}{
		"certificate of the endpoint": {endpoint.Certificate().Raw, true},
		// all servers of httptest share the same certificate, so another server's certificate would be trusted as well
		"unrelated certificate": {newSelfSignedCertificate(t), false},
	} {
		caFile := filepath.Join(t.TempDir(), "ca.pem")
		content := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tc.certificate})

		if err := os.WriteFile(caFile, content, 0o600); err != nil {
			t.Fatal(err)
		}

		c := &S3Client{
			TLSCAFile:      caFile,
			Region:         "eu-central-1",
			AccessKey:      "key",
			SecretKey:      "secret",
			ForcePathStyle: true,
			Endpoint:       endpoint.URL,
		}

		client, err := getClient(c)
		if err != nil {
			t.Fatal(err)
		}

		_, err = client.ListBuckets(context.Background(), &s3.ListBucketsInput{}, func(o *s3.Options) {
			o.RetryMaxAttempts = 1
		})

		if tc.success && err != nil {
			t.Errorf("%s: request failed: %v", name, err)
		}

		if !tc.success && err == nil {
			t.Errorf("%s: expected the certificate of the endpoint to be rejected", name)
		}
	}
}

// newSelfSignedCertificate returns a DER encoded self-signed CA certificate for 127.0.0.1, unrelated to the one of httptest
func newSelfSignedCertificate(t *testing.T) []byte {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "backmon test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
	}

	certificate, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}

	return certificate
}

func TestS3Client_httpClient_rejectsInvalidTLSCAFile(t *testing.T) {
	c := &S3Client{TLSCAFile: filepath.Join(t.TempDir(), "missing.pem"), Region: "eu-central-1", AccessKey: "key", SecretKey: "secret"}

	if _, err := c.httpClient(); err == nil {
		t.Error("expected an error from httpClient")
	}
}

// With static keys and assume_role_arn, the AssumeRole request to STS must also go through the proxy
func TestS3Client_assumeRoleWithStaticKeys_usesProxy(t *testing.T) {
	var mu sync.Mutex
	var proxiedHosts []string

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		proxiedHosts = append(proxiedHosts, r.Host)
		mu.Unlock()

		http.Error(w, "test proxy", http.StatusBadGateway)
	}))
	defer proxy.Close()

	c := &S3Client{
		Proxy:          proxy.URL,
		Region:         "eu-central-1",
		AccessKey:      "key",
		SecretKey:      "secret",
		AssumeRoleArn:  "arn:aws:iam::123456789012:role/backmon",
		ForcePathStyle: true,
		Endpoint:       "http://s3.invalid",
	}

	client, err := getClient(c)
	if err != nil {
		t.Fatal(err)
	}

	// the request fails at the test proxy; only the first attempt matters, so don't wait for the SDK's retries
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = client.ListBuckets(ctx, &s3.ListBucketsInput{})

	mu.Lock()
	defer mu.Unlock()

	for _, host := range proxiedHosts {
		if strings.HasPrefix(host, "sts.") {
			return
		}
	}

	t.Errorf("the AssumeRole request to STS did not go through the proxy, the proxy saw %v", proxiedHosts)
}
