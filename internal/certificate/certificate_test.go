package certificate

import (
	"crypto/rsa"
	"crypto/x509"
	"reflect"
	"testing"
	"time"

	"software.sslmate.com/src/go-pkcs12"
)

// decode opens bundle without a passphrase, as Octavia does, and returns its
// RSA key and certificate.
func decode(t *testing.T, bundle []byte) (*rsa.PrivateKey, *x509.Certificate) {
	t.Helper()
	key, cert, err := pkcs12.Decode(bundle, "")
	if err != nil {
		t.Fatalf("decoding the bundle: %v", err)
	}
	rsaKey, ok := key.(*rsa.PrivateKey)
	if !ok {
		t.Fatalf("bundle holds a %T, want an RSA key", key)
	}
	return rsaKey, cert
}

// TestSelfSigned confirms a bundle holds an RSA 2048 key and its self-signed
// server certificate for the host name alone, valid now and for one year, and
// that a second bundle for the same name has another key and serial.
func TestSelfSigned(t *testing.T) {
	const name = "a.dizzy.invalid"
	bundle, err := SelfSigned(name)
	if err != nil {
		t.Fatalf("SelfSigned: %v", err)
	}
	key, cert := decode(t, bundle)

	if bits := key.N.BitLen(); bits != 2048 {
		t.Errorf("key has %d bits, want 2048", bits)
	}
	if !key.PublicKey.Equal(cert.PublicKey) {
		t.Error("the certificate does not carry the key's public half")
	}
	if cert.Subject.CommonName != name || !reflect.DeepEqual(cert.DNSNames, []string{name}) {
		t.Errorf("certificate names = %q and %v, want %q as common name and only DNS name", cert.Subject.CommonName, cert.DNSNames, name)
	}
	if err := cert.CheckSignature(cert.SignatureAlgorithm, cert.RawTBSCertificate, cert.Signature); err != nil {
		t.Errorf("the certificate is not signed by its own key: %v", err)
	}
	if want := x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment; cert.KeyUsage != want {
		t.Errorf("key usage = %b, want %b", cert.KeyUsage, want)
	}
	if !reflect.DeepEqual(cert.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}) {
		t.Errorf("extended key usage = %v, want server authentication alone", cert.ExtKeyUsage)
	}
	if now := time.Now(); now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
		t.Errorf("certificate is valid from %v to %v, which does not include now", cert.NotBefore, cert.NotAfter)
	}
	if want := cert.NotBefore.AddDate(1, 0, 0); !cert.NotAfter.Equal(want) {
		t.Errorf("certificate ends %v, want one year after its start, %v", cert.NotAfter, want)
	}

	again, err := SelfSigned(name)
	if err != nil {
		t.Fatalf("SelfSigned again: %v", err)
	}
	otherKey, otherCert := decode(t, again)
	if key.Equal(otherKey) {
		t.Error("two calls returned the same key")
	}
	if cert.SerialNumber.Cmp(otherCert.SerialNumber) == 0 {
		t.Error("two calls returned the same serial")
	}
}

func TestSelfSignedRejectsEmptyName(t *testing.T) {
	bundle, err := SelfSigned("")
	if want := "certificate needs a host name"; err == nil || err.Error() != want {
		t.Errorf("SelfSigned of an empty name = %v, want %q", err, want)
	}
	if bundle != nil {
		t.Errorf("SelfSigned of an empty name returned %d bytes, want none", len(bundle))
	}
}
