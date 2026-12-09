package main

import (
	"encoding/binary"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ---------- DNS test messages ----------

// dnsName encodes name with no compression.
func dnsName(name string) []byte {
	var b []byte
	for _, label := range strings.Split(name, ".") {
		b = append(b, byte(len(label)))
		b = append(b, label...)
	}
	return append(b, 0)
}

// dnsRR builds one resource record of class IN, with the cache flush bit
// that mDNS replies carry.
func dnsRR(name []byte, rtype uint16, data []byte) []byte {
	b := append([]byte{}, name...)
	b = binary.BigEndian.AppendUint16(b, rtype)
	b = binary.BigEndian.AppendUint16(b, 0x8001)
	b = binary.BigEndian.AppendUint32(b, 120)
	b = binary.BigEndian.AppendUint16(b, uint16(len(data)))
	return append(b, data...)
}

// dnsReply builds a reply with no questions. The first record starts at
// offset 12.
func dnsReply(records ...[]byte) []byte {
	b := []byte{0, 0, 0x84, 0, 0, 0, 0, byte(len(records)), 0, 0, 0, 0}
	for _, r := range records {
		b = append(b, r...)
	}
	return b
}

// ptrReply names one instance of the service, with no port. The PTR data is
// the instance label and a pointer to the service name at offset 12.
func ptrReply(instance string) []byte {
	data := append([]byte{byte(len(instance))}, instance...)
	data = append(data, 0xc0, 12)
	return dnsReply(
		dnsRR(dnsName(adbService), dnsPTR, data),
		dnsRR(dnsName("Android.local"), 1, []byte{127, 0, 0, 1}), // an A record
	)
}

// srvReply gives the port of one instance. The target name is "Android" and
// a pointer to the "local" label of the owner name.
func srvReply(instance string, port int) []byte {
	owner := dnsName(instance + "." + adbService)
	local := 12 + len(owner) - len("local") - 2
	data := []byte{0, 0, 0, 0}
	data = binary.BigEndian.AppendUint16(data, uint16(port))
	data = append(data, byte(len("Android")))
	data = append(data, "Android"...)
	data = append(data, 0xc0, byte(local))
	return dnsReply(dnsRR(owner, dnsSRV, data))
}

const testInstance = "adb-G9N0123456789-AbCdEf"

func TestDNSReplies(t *testing.T) {
	instances, port := adbServiceInfo(ptrReply(testInstance))
	if port != 0 || len(instances) != 1 || instances[0] != testInstance+"."+adbService {
		t.Errorf("PTR reply: instances %q, port %d", instances, port)
	}

	msg := srvReply(testInstance, 41234)
	if _, port := adbServiceInfo(msg); port != 41234 {
		t.Errorf("SRV reply: port %d, want 41234", port)
	}
	records, err := parseDNS(msg)
	if err != nil || len(records) != 1 {
		t.Fatalf("SRV reply: %d records, %v", len(records), err)
	}
	if target, _, err := readName(msg, records[0].off+6); err != nil || target != "Android.local" {
		t.Errorf("SRV target: %q %v, want Android.local", target, err)
	}

	// An SRV record of another service gives no port.
	other := dnsReply(dnsRR(dnsName("tv._googlecast._tcp.local"), dnsSRV, []byte{0, 0, 0, 0, 0x1f, 0x49, 0}))
	if _, port := adbServiceInfo(other); port != 0 {
		t.Errorf("other service: port %d, want 0", port)
	}
}

func TestDNSQueryGivesNoRecords(t *testing.T) {
	records, err := parseDNS(dnsQuery(adbService, dnsPTR))
	if err != nil || records != nil {
		t.Errorf("query: %v %v, want no records", records, err)
	}
}

func TestDNSBadMessages(t *testing.T) {
	// A cut message must give an error, not a panic.
	for _, msg := range [][]byte{ptrReply(testInstance), srvReply(testInstance, 41234)} {
		for i := range msg {
			adbServiceInfo(msg[:i])
		}
	}
	// A name that points to itself must not loop.
	loop := dnsReply([]byte{0xc0, 12})
	if _, err := parseDNS(loop); err == nil {
		t.Error("pointer loop: no error")
	}
}

// fakeMDNS answers mDNS queries on 127.0.0.1, as the box does. It names the
// instance in its PTR reply, and gives the port only for an SRV query.
func fakeMDNS(t *testing.T, port int) net.Addr {
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			name, next, err := readName(buf[:n], 12)
			if err != nil || next+2 > n {
				continue
			}
			switch qtype := binary.BigEndian.Uint16(buf[next:]); {
			case qtype == dnsPTR && name == adbService:
				pc.WriteTo(ptrReply(testInstance), from)
			case qtype == dnsSRV && name == testInstance+"."+adbService:
				pc.WriteTo(srvReply(testInstance, port), from)
			}
		}
	}()
	return pc.LocalAddr()
}

func TestMDNSAsk(t *testing.T) {
	responder := fakeMDNS(t, 41234)
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	port := mdnsAsk(conn, []net.Addr{responder}, net.IPv4(127, 0, 0, 1), 2*time.Second)
	if port != 41234 {
		t.Errorf("port %d, want 41234", port)
	}
}

func TestMDNSAskSkipsOtherDevices(t *testing.T) {
	responder := fakeMDNS(t, 41234)
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// The replies come from 127.0.0.1, so they are not from the box.
	port := mdnsAsk(conn, []net.Addr{responder}, net.IPv4(127, 0, 0, 2), 300*time.Millisecond)
	if port != 0 {
		t.Errorf("port %d from another device, want 0", port)
	}
}

// ---------- port scan and connect ----------

func portOf(t *testing.T, addr string) int {
	_, p, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	n, _ := strconv.Atoi(p)
	return n
}

// closedPort returns a port of 127.0.0.1 that refuses connections.
func closedPort(t *testing.T) int {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := portOf(t, ln.Addr().String())
	ln.Close()
	return p
}

// junkServerNear starts a service that is not ADB on a free port within 10
// of port, and returns its port. The scan must skip it.
func junkServerNear(t *testing.T, port int) int {
	for d := 1; d <= 10; d++ {
		for _, p := range []int{port - d, port + d} {
			ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p)))
			if err != nil {
				continue
			}
			t.Cleanup(func() { ln.Close() })
			go func() {
				for {
					c, err := ln.Accept()
					if err != nil {
						return
					}
					c.Write([]byte("HTTP/1.0 400 Bad Request\r\n\r\n"))
					c.Close()
				}
			}()
			return p
		}
	}
	t.Fatal("no free port near the fake box")
	return 0
}

func TestScanForADB(t *testing.T) {
	key, _ := testKeys(t)
	adb := portOf(t, fakeTLSBox(t, &key.PublicKey))
	junk := junkServerNear(t, adb)
	first, last := min(adb, junk)-2, max(adb, junk)+2
	if got := scanForADB("127.0.0.1", first, last); got != adb {
		t.Errorf("scan found port %d, want %d (the port %d is not ADB)", got, adb, junk)
	}
	if got := scanForADB("127.0.0.1", junk, junk); got != 0 {
		t.Errorf("scan of the junk port found %d, want 0", got)
	}
}

func TestRefused(t *testing.T) {
	_, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(closedPort(t))), 5*time.Second)
	if err == nil || !refused(err) {
		t.Errorf("refused(%v) = false", err)
	}
}

// The scenario of a power cycle: the old port refuses the connection, and the
// box has Wireless debugging on another port.
func TestConnectFindsNewPort(t *testing.T) {
	key, _ := testKeys(t)
	conf, err := adbTLSConfig(key)
	if err != nil {
		t.Fatal(err)
	}
	adb := portOf(t, fakeTLSBox(t, &key.PublicKey))
	f := &portFinder{host: "127.0.0.1", mdns: func(net.IP) int { return 0 }, first: adb - 2, last: adb + 2, every: time.Minute}
	b := newBox("127.0.0.1", strconv.Itoa(closedPort(t)), key, conf, f.find)
	c, err := b.connect()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if b.port != strconv.Itoa(adb) || !c.encrypted {
		t.Errorf("connected on port %s, encrypted %v; want port %d, encrypted", b.port, c.encrypted, adb)
	}
	if out, err := c.shell("echo hi"); err != nil || out != "tls:shell:echo hi" {
		t.Errorf("shell: %q %v", out, err)
	}
}

func TestConnectWithNoADBPort(t *testing.T) {
	key, _ := testKeys(t)
	b := newBox("127.0.0.1", strconv.Itoa(closedPort(t)), key, nil, func() (string, string) { return "", "" })
	_, err := b.connect()
	if err == nil || !refused(err) || !strings.Contains(err.Error(), "Turn on Wireless debugging") {
		t.Errorf("got %v, want a refused connection and the Wireless debugging hint", err)
	}
}

// A port that answers but fails the ADB connect is the right port with
// another problem, so ad-mute must not look for another port.
func TestConnectNoSearchWhenPortAnswers(t *testing.T) {
	key, _ := testKeys(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	searched := false
	b := newBox("127.0.0.1", strconv.Itoa(portOf(t, ln.Addr().String())), key, nil,
		func() (string, string) { searched = true; return "", "" })
	if _, err := b.connect(); err == nil {
		t.Error("no error from a port that closes the connection")
	}
	if searched {
		t.Error("connect looked for another port")
	}
}

// A found port where the TV rejects the key must not keep ad-mute from the
// port from -target, such as port 5555 after "adb tcpip 5555".
func TestConnectGoesBackToTargetPort(t *testing.T) {
	key, other := testKeys(t)
	conf, err := adbTLSConfig(key)
	if err != nil {
		t.Fatal(err)
	}
	home := strconv.Itoa(portOf(t, fakeTLSBox(t, &key.PublicKey)))
	b := newBox("127.0.0.1", home, key, conf, nil)
	b.port = strconv.Itoa(portOf(t, fakeTLSBox(t, &other.PublicKey))) // as if found by a search
	c, err := b.connect()
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	if b.port != home {
		t.Errorf("connected on port %s, want the port from -target %s", b.port, home)
	}
}

func TestFinderUsesMDNSFirst(t *testing.T) {
	f := &portFinder{host: "127.0.0.1", mdns: func(net.IP) int { return 41234 }, first: 1, last: 0, every: time.Minute}
	if port, how := f.find(); port != "41234" || how != "mDNS" {
		t.Errorf("find: %q %q, want 41234 by mDNS", port, how)
	}
	if !f.lastScan.IsZero() {
		t.Error("find scanned after an mDNS answer")
	}
}

func TestFinderScansOncePerInterval(t *testing.T) {
	key, _ := testKeys(t)
	adb := portOf(t, fakeTLSBox(t, &key.PublicKey))
	want := strconv.Itoa(adb)
	f := &portFinder{host: "127.0.0.1", mdns: func(net.IP) int { return 0 }, first: adb, last: adb, every: time.Minute}
	if port, how := f.find(); port != want || how != "port scan" {
		t.Errorf("first find: %q %q, want %s by port scan", port, how, want)
	}
	if port, _ := f.find(); port != "" {
		t.Errorf("second find within a minute: %q, want no scan", port)
	}
	f.lastScan = time.Now().Add(-2 * time.Minute)
	if port, _ := f.find(); port != want {
		t.Errorf("find after a minute: %q, want %s", port, want)
	}
}
