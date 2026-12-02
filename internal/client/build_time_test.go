package client

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"math/big"
	"net"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"radio-gaga/internal/models"
)

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newTestCA(t *testing.T, name string, around time.Time) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             around.AddDate(-30, 0, 0),
		NotAfter:              around.AddDate(30, 0, 0),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return testCA{cert: cert, key: key}
}

func (ca testCA) issue(t *testing.T, notBefore, notAfter time.Time, dnsNames []string, ips []net.IP) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "broker"},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		DNSNames:     dnsNames,
		IPAddresses:  ips,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// startTLSBroker accepts every MQTT CONNECT that survives the TLS handshake.
func startTLSBroker(t *testing.T, cert tls.Certificate) string {
	t.Helper()
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				if conn.(*tls.Conn).Handshake() != nil {
					return
				}
				_, _ = conn.Write([]byte{0x20, 0x02, 0x00, 0x00}) // CONNACK, accepted
				_, _ = io.Copy(io.Discard, conn)
			}()
		}
	}()
	return "ssl://" + listener.Addr().String()
}

func TestStockTLSUsesBuildTimeAsClockFloor(t *testing.T) {
	built := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	behind := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	ahead := built.AddDate(1, 0, 0)
	previousBuild, previousEnsure := buildTime, ensureVerifiedClock
	defer func() { buildTime, ensureVerifiedClock = previousBuild, previousEnsure }()
	buildTime = built
	ensureVerifiedClock = func(*models.NTPConfig, bool) error { return fmt.Errorf("NTP unavailable") }

	ca := newTestCA(t, "own CA", built)
	otherCA := newTestCA(t, "other CA", built)
	localhost := []net.IP{net.ParseIP("127.0.0.1")}
	for _, test := range []struct {
		name               string
		signer             testCA
		notBefore, expires time.Time
		dnsNames           []string
		ips                []net.IP
		clock              time.Time
		librescoot         bool
		connects           bool
	}{
		{"issued before build, clock behind", ca, built.AddDate(0, -1, 0), built.AddDate(0, 2, 0), nil, localhost, behind, false, true},
		{"signed by another CA", otherCA, built.AddDate(0, -1, 0), built.AddDate(0, 2, 0), nil, localhost, behind, false, false},
		{"wrong hostname", ca, built.AddDate(0, -1, 0), built.AddDate(0, 2, 0), []string{"mqtt.example.org"}, nil, behind, false, false},
		{"expired, clock ahead", ca, built.AddDate(0, -1, 0), built.AddDate(0, 2, 0), nil, localhost, ahead, false, false},
		{"expired before build, clock behind", ca, behind.AddDate(-1, 0, 0), built.AddDate(0, -1, 0), nil, localhost, behind, false, false},
		{"issued after build, clock behind", ca, built.AddDate(0, 0, 1), built.AddDate(0, 3, 0), nil, localhost, behind, false, false},
		{"Librescoot keeps its clock policy", ca, built.AddDate(0, -1, 0), built.AddDate(0, 2, 0), nil, localhost, behind, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			broker := startTLSBroker(t, test.signer.issue(t, test.notBefore, test.expires, test.dnsNames, test.ips))
			roots := x509.NewCertPool()
			roots.AddCert(ca.cert)
			clock := test.clock
			opts := mqtt.NewClientOptions().AddBroker(broker).
				SetTLSConfig(&tls.Config{RootCAs: roots, Time: func() time.Time { return clock }}).
				SetConnectTimeout(2 * time.Second).SetAutoReconnect(false)
			config := &models.Config{NTP: models.NTPConfig{Enabled: false}}
			client, err := createMQTTClient(config, opts, "", nil, nil, test.librescoot)
			if client != nil {
				client.Disconnect(0)
			}
			if test.connects && err != nil {
				t.Fatalf("connection failed: %v", err)
			}
			if !test.connects && err == nil {
				t.Fatal("connection succeeded")
			}
			if opts.TLSConfig.InsecureSkipVerify {
				t.Fatal("TLS verification was disabled")
			}
		})
	}
}
