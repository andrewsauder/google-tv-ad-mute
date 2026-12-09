package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	keysOnce          sync.Once
	testKey, otherKey *rsa.PrivateKey
)

// testKeys returns two RSA keys, made once for all tests.
func testKeys(t *testing.T) (*rsa.PrivateKey, *rsa.PrivateKey) {
	keysOnce.Do(func() {
		testKey, _ = rsa.GenerateKey(rand.Reader, 2048)
		otherKey, _ = rsa.GenerateKey(rand.Reader, 2048)
	})
	if testKey == nil || otherKey == nil {
		t.Fatal("no test keys")
	}
	return testKey, otherKey
}

// fakeTLSBox serves encrypted ADB on 127.0.0.1, as the Wireless debugging
// port of the box does. It trusts only the key trusted. Each shell command
// gets the reply "tls:" and the service name. It returns the address.
func fakeTLSBox(t *testing.T, trusted *rsa.PublicKey) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	conf := fakeBoxTLSConfig(t, trusted)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serveTLSBox(c, conf)
		}
	}()
	return ln.Addr().String()
}

// fakeBoxTLSConfig returns the TLS settings of the fake box. The box names a
// certificate authority in its request, as adbd can, so the test also shows
// that ad-mute sends its certificate when the issuer does not match.
func fakeBoxTLSConfig(t *testing.T, trusted *rsa.PublicKey) *tls.Config {
	boxKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "fake box"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		BasicConstraintsValid: true,
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &boxKey.PublicKey, boxKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: boxKey}},
		ClientAuth:   tls.RequireAnyClientCert,
		ClientCAs:    pool,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			cert, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			if pub, ok := cert.PublicKey.(*rsa.PublicKey); !ok || !pub.Equal(trusted) {
				return errors.New("unknown key")
			}
			return nil
		},
	}
}

func serveTLSBox(c net.Conn, conf *tls.Config) {
	defer c.Close()
	d := &adbConn{c: c}
	if m, err := d.recv(5 * time.Second); err != nil || m.cmd != cmdCNXN {
		return
	}
	d.send(cmdSTLS, stlsVersion, 0, nil)
	if m, err := d.recv(5 * time.Second); err != nil || m.cmd != cmdSTLS {
		return
	}
	tc := tls.Server(c, conf)
	if tc.Handshake() != nil {
		return
	}
	d.c = tc
	d.send(cmdCNXN, adbVersion, maxData, []byte("device::\x00"))
	for i := uint32(100); ; i++ {
		m, err := d.recv(5 * time.Second)
		if err != nil {
			return
		}
		if m.cmd != cmdOPEN {
			continue // the OKAY and CLSE of ad-mute
		}
		d.send(cmdOKAY, i, m.arg0, nil)
		d.send(cmdWRTE, i, m.arg0, []byte("tls:"+strings.TrimSuffix(string(m.data), "\x00")))
		d.send(cmdCLSE, i, m.arg0, nil)
	}
}

func TestTLSConnect(t *testing.T) {
	key, _ := testKeys(t)
	conf, err := adbTLSConfig(key)
	if err != nil {
		t.Fatal(err)
	}
	a, err := dialADB(fakeTLSBox(t, &key.PublicKey), key, conf)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if !a.encrypted {
		t.Error("connection not marked as encrypted")
	}
	for i := 0; i < 2; i++ {
		out, err := a.shell("input keyevent KEYCODE_VOLUME_MUTE")
		if err != nil || out != "tls:shell:input keyevent KEYCODE_VOLUME_MUTE" {
			t.Fatalf("shell: %q %v", out, err)
		}
	}
}

func TestTLSConnectUntrustedKey(t *testing.T) {
	key, other := testKeys(t)
	conf, err := adbTLSConfig(key)
	if err != nil {
		t.Fatal(err)
	}
	_, err = dialADB(fakeTLSBox(t, &other.PublicKey), key, conf)
	if err == nil || !strings.Contains(err.Error(), "does it trust the ad-mute key") {
		t.Fatalf("got %v, want an error about the key", err)
	}
}

func TestTLSWithoutSettings(t *testing.T) {
	key, _ := testKeys(t)
	_, err := dialADB(fakeTLSBox(t, &key.PublicKey), key, nil)
	if err == nil || !strings.Contains(err.Error(), "encrypted connection") {
		t.Fatalf("got %v, want an error about the encrypted connection", err)
	}
}
