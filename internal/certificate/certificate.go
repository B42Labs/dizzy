// Package certificate creates the throwaway server certificates dizzy
// terminates TLS with at a load balancer.
package certificate

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"time"

	"software.sslmate.com/src/go-pkcs12"
)

// SelfSigned returns a new self-signed server certificate for the host name
// name and its RSA 2048 key as one PKCS12 bundle without a passphrase, the
// form Octavia reads a listener's certificate in. The certificate is valid from
// one hour ago, so a cloud whose clock runs behind accepts it, for one year.
// Key and serial come from crypto/rand, so no two calls return the same bundle.
// The bundle holds the private key: a caller must not log or record it.
func SelfSigned(name string) ([]byte, error) {
	if name == "" {
		return nil, errors.New("certificate needs a host name")
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, fmt.Errorf("generating key: %w", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, fmt.Errorf("creating certificate: %w", err)
	}
	notBefore := time.Now().Add(-time.Hour)
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: name},
		DNSNames:              []string{name},
		NotBefore:             notBefore,
		NotAfter:              notBefore.AddDate(1, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, fmt.Errorf("creating certificate: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("creating certificate: %w", err)
	}
	bundle, err := pkcs12.Modern2023.Encode(key, cert, nil, "")
	if err != nil {
		return nil, fmt.Errorf("encoding PKCS12 bundle: %w", err)
	}
	return bundle, nil
}
