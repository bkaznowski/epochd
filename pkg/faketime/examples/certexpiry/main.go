// Command certexpiry is a service that watches its TLS certificate and reports
// when it needs renewing.
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"log"
	"math/big"
	"time"
)

const renewBefore = 30 * 24 * time.Hour

func main() {
	cert, err := selfSigned(
		time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2030, 4, 1, 0, 0, 0, 0, time.UTC),
	)
	if err != nil {
		log.Fatal(err)
	}

	roots := x509.NewCertPool()
	roots.AddCert(cert)

	for {
		// Verify reads the wall clock itself, as a TLS handshake would.
		switch _, err := cert.Verify(x509.VerifyOptions{Roots: roots}); {
		case err != nil:
			fmt.Println("expired")
		case time.Until(cert.NotAfter) < renewBefore:
			fmt.Println("renew")
		default:
			fmt.Println("ok")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func selfSigned(notBefore, notAfter time.Time) (*x509.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "example"},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	return x509.ParseCertificate(der)
}
