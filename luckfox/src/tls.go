package main

// Encrypted ADB.
//
// The Wireless debugging port of Android 11 and later accepts only encrypted
// ADB. The box answers the CNXN message of ad-mute with STLS. ad-mute sends
// STLS back, and both sides then run a TLS 1.3 handshake on the same TCP
// connection:
//
//   - ad-mute shows a certificate that holds the public key of its ADB key.
//     The box accepts the connection only if that key is on its list of
//     trusted keys. This is the list that "Always allow" adds a key to. The
//     box shows no Allow prompt on this port.
//   - The box shows its own certificate. Nothing can check it, so adb accepts
//     any certificate here, and so does ad-mute. Plain ADB has no check of
//     the box at all, so this is no step back.
//
// After the handshake, the box sends CNXN, and the usual ADB messages follow
// inside the TLS connection.

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"time"
)

const (
	cmdSTLS     = 0x534c5453
	stlsVersion = 0x01000000
)

// adbTLSConfig returns the TLS settings for the encrypted ADB of key.
func adbTLSConfig(key *rsa.PrivateKey) (*tls.Config, error) {
	// The fields follow the certificate that adb makes. The box reads only
	// the public key, so the dates and names do not matter.
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject: pkix.Name{
			Country:      []string{"US"},
			Organization: []string{"Android"},
			CommonName:   "Adb",
		},
		NotBefore:             time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:              time.Date(2049, 12, 31, 0, 0, 0, 0, time.UTC),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	cert := &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		MaxVersion: tls.VersionTLS13,
		// The certificate of the box has no chain to check. See the top of
		// this file.
		InsecureSkipVerify: true,
		// The certificate request of the box can name the keys that it
		// trusts as certificate authorities. With Certificates, Go sends a
		// certificate only if its issuer is on that list, and a self-signed
		// certificate is not. GetClientCertificate sends it in every case.
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return cert, nil
		},
	}, nil
}

// startTLS answers the STLS request of the box, and runs the TLS handshake.
// After it, a.c is the TLS connection.
func (a *adbConn) startTLS(tlsConf *tls.Config) error {
	if tlsConf == nil {
		return errors.New("box asks for an encrypted connection, and ad-mute has no TLS settings")
	}
	if err := a.send(cmdSTLS, stlsVersion, 0, nil); err != nil {
		return err
	}
	tc := tls.Client(a.c, tlsConf)
	tc.SetDeadline(time.Now().Add(10 * time.Second))
	if err := tc.Handshake(); err != nil {
		return fmt.Errorf("TLS handshake: %w", err)
	}
	tc.SetDeadline(time.Time{})
	a.c = tc
	a.encrypted = true
	return nil
}
