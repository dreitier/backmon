package config

import (
	"crypto/x509"
	"errors"
	"fmt"
	"os"
)

// LoadCertPool returns the system CA certificates together with the PEM encoded CA certificates of caFile
func LoadCertPool(caFile string) (*x509.CertPool, error) {
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("unable to read CA file: %w", err)
	}

	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}

	if !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("CA file contains no PEM encoded certificate")
	}

	return pool, nil
}
