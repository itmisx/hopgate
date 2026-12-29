package certs

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/itmisx/hopgate/internal/store"
)

// SelfSigned returns a server configuration with a certificate of our own,
// which is made the first time and kept in the database. Clients recognize it by its
// fingerprint, so neither names nor dates in it matter.
func SelfSigned(db *store.Store, name string) (conf *tls.Config, fingerprint string, err error) {
	b, err := db.Get(store.LinkCert)
	if b == nil && err == nil {
		b, err = replace(db, name)
	}
	if err != nil {
		return nil, "", err
	}
	// Not replaced if it is damaged: other clusters would refuse a new one.
	c, err := tls.X509KeyPair(b, b)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", store.LinkCert, err)
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{c}}, fingerprintOf(c.Leaf), nil
}

// Reset replaces the certificate, after its key was stolen for example.
func Reset(db *store.Store, name string) error {
	_, err := replace(db, name)
	return err
}

func replace(db *store.Store, name string) ([]byte, error) {
	b, err := generate(name)
	if err != nil {
		return nil, err
	}
	return b, db.Put(store.LinkCert, b)
}

func generate(name string) ([]byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "hopgate " + name},
		NotBefore: time.Now().Add(-24 * time.Hour), NotAfter: time.Now().AddDate(100, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	cert, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		return nil, err
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private})...), nil
}

// fingerprintOf is the SHA-256 of the public key.
func fingerprintOf(c *x509.Certificate) string {
	b := sha256.Sum256(c.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(b[:])
}

// Pinned returns a client configuration that accepts only the server with this
// fingerprint, whoever has signed its certificate.
func Pinned(fingerprint string) *tls.Config {
	return &tls.Config{
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true, // VerifyConnection does it
		VerifyConnection: func(s tls.ConnectionState) error {
			if len(s.PeerCertificates) == 0 || subtle.ConstantTimeCompare([]byte(fingerprintOf(s.PeerCertificates[0])), []byte(fingerprint)) != 1 {
				return errors.New("目标集群的证书指纹不匹配，可能连接到了错误的地址，或目标集群的数据已重置")
			}
			return nil
		},
	}
}
