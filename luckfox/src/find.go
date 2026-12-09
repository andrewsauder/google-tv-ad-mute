package main

// The search for the ADB port.
//
// The box turns off Wireless debugging at each restart. When you turn it on
// again, the box picks a new random port. So when the last port of the box
// refuses the connection, ad-mute looks for the new port:
//
//  1. It asks over mDNS (multicast DNS). The box announces the port of
//     Wireless debugging as the service _adb-tls-connect._tcp. This is the
//     same lookup as "adb mdns services" on a PC.
//  2. If no answer comes, it scans the high ports of the box, at most once in
//     each scanEvery.
//
// A refused connection shows that the box is on. While the box is off, or at
// another IP address, nothing answers, and ad-mute does not look.

import (
	"crypto/rsa"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// The kernel of the box picks the port of Wireless debugging from its
	// range of free ports. On Linux, this range starts at 32768.
	scanFirst = 32768
	scanLast  = 65535

	scanWorkers  = 200                    // connection attempts at the same time
	scanTimeout  = 500 * time.Millisecond // wait for each connection attempt
	probeTimeout = 2 * time.Second        // wait for the ADB reply on an open port
	scanEvery    = time.Minute            // time between two scans

	mdnsWait = 2 * time.Second // wait for the mDNS reply of the box
)

// box is the Onn box: its address, and the key and TLS settings for ADB.
type box struct {
	host string // IP address of the box
	home string // port from -target
	port string // port of the last connection, at first home
	key  *rsa.PrivateKey
	tls  *tls.Config

	// findPort looks for the ADB port of the box. It returns "" if it finds
	// none, and else the port and the method that found it. Nil turns off
	// the search.
	findPort func() (port, how string)
}

func newBox(host, port string, key *rsa.PrivateKey, tlsConf *tls.Config, findPort func() (string, string)) *box {
	return &box{host: host, home: port, port: port, key: key, tls: tlsConf, findPort: findPort}
}

func (b *box) addr() string { return net.JoinHostPort(b.host, b.port) }

// connect connects to the box. If the port refuses the connection, connect
// looks for the new ADB port, and remembers it.
func (b *box) connect() (*adbConn, error) {
	c, err := dialADB(b.addr(), b.key, b.tls)
	if err == nil {
		return c, nil
	}
	// The port from -target can work again while a found port fails, such as
	// after "adb tcpip 5555" on the PC. A found port fails for good when the
	// TV does not trust the key on it.
	if b.port != b.home {
		if c, homeErr := dialADB(net.JoinHostPort(b.host, b.home), b.key, b.tls); homeErr == nil {
			b.port = b.home
			return c, nil
		}
	}
	if !refused(err) || b.findPort == nil {
		return nil, err
	}
	port, how := b.findPort()
	if port == "" {
		return nil, fmt.Errorf("%w. No other ADB port answers. Turn on Wireless debugging on the TV", err)
	}
	log.Printf("Found ADB on port %s of %s (%s)", port, b.host, how)
	b.port = port
	return dialADB(b.addr(), b.key, b.tls)
}

// wsaeConnRefused is the Windows code for a refused connection. The tests
// also run on Windows.
const wsaeConnRefused = syscall.Errno(10061)

// refused reports whether err comes from a refused TCP connection.
func refused(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, wsaeConnRefused)
}

// portFinder looks for the ADB port of one box.
type portFinder struct {
	host        string
	mdns        func(ip net.IP) int // mdnsPort in ad-mute. The tests replace it.
	first, last int                 // the port range of the scan
	every       time.Duration       // time between two scans
	lastScan    time.Time
}

// find asks over mDNS first. If no answer comes, it scans the box, unless the
// last scan was less than f.every ago.
func (f *portFinder) find() (port, how string) {
	if ip := net.ParseIP(f.host); ip != nil {
		if p := f.mdns(ip); p != 0 {
			return strconv.Itoa(p), "mDNS"
		}
	}
	if !f.lastScan.IsZero() && time.Since(f.lastScan) < f.every {
		return "", ""
	}
	f.lastScan = time.Now()
	if p := scanForADB(f.host, f.first, f.last); p != 0 {
		return strconv.Itoa(p), "port scan"
	}
	return "", ""
}

// ---------- port scan ----------

// scanForADB returns the lowest port from first to last on which an ADB
// service answers, or 0 if none does.
func scanForADB(host string, first, last int) int {
	ports := make(chan int)
	var mu sync.Mutex
	var found []int
	var wg sync.WaitGroup
	for i := 0; i < scanWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range ports {
				c, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(p)), scanTimeout)
				if err != nil {
					continue
				}
				ok := isADB(c)
				c.Close()
				if ok {
					mu.Lock()
					found = append(found, p)
					mu.Unlock()
				}
			}
		}()
	}
	for p := first; p <= last; p++ {
		ports <- p
	}
	close(ports)
	wg.Wait()
	if len(found) == 0 {
		return 0
	}
	sort.Ints(found)
	return found[0]
}

// isADB reports whether an ADB service answers on c. Other services of the
// box can also use high ports. A plain ADB port answers CNXN with AUTH or
// CNXN, and a Wireless debugging port answers with STLS.
func isADB(c net.Conn) bool {
	a := &adbConn{c: c}
	if a.send(cmdCNXN, adbVersion, maxData, []byte("host::\x00")) != nil {
		return false
	}
	m, err := a.recv(probeTimeout)
	return err == nil && (m.cmd == cmdSTLS || m.cmd == cmdAUTH || m.cmd == cmdCNXN)
}

// ---------- mDNS ----------

const (
	adbService = "_adb-tls-connect._tcp.local"
	dnsPTR     = 12 // record type that names each instance of a service
	dnsSRV     = 33 // record type that gives the host and port of an instance
)

var mdnsGroup = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}

// mdnsPort asks over mDNS for the Wireless debugging port of the box at ip.
// It returns 0 if no answer comes within mdnsWait.
func mdnsPort(ip net.IP) int {
	conn, err := listenMDNS()
	if err != nil {
		return 0
	}
	defer conn.Close()
	// The query goes to the mDNS group, and also straight to the box.
	dests := []net.Addr{mdnsGroup, &net.UDPAddr{IP: ip, Port: mdnsGroup.Port}}
	return mdnsAsk(conn, dests, ip, mdnsWait)
}

// listenMDNS opens a socket for the mDNS replies. The socket joins the mDNS
// group on port 5353, so it gets the replies that go to the group. If that
// fails, the socket uses a free port, and gets only the replies that go
// straight to it.
func listenMDNS() (net.PacketConn, error) {
	if c, err := net.ListenMulticastUDP("udp4", nil, mdnsGroup); err == nil {
		return c, nil
	}
	return net.ListenPacket("udp4", ":0")
}

// mdnsAsk sends the query for adbService to each of dests, and returns the
// port of the first reply from ip. It returns 0 if no port comes within wait.
// A reply can name an instance of the service with no port. mdnsAsk then
// asks for the port of that instance.
func mdnsAsk(conn net.PacketConn, dests []net.Addr, ip net.IP, wait time.Duration) int {
	ask := func(name string, qtype uint16) {
		q := dnsQuery(name, qtype)
		for _, d := range dests {
			conn.WriteTo(q, d) // a failed destination is no reason to stop
		}
	}
	ask(adbService, dnsPTR)
	asked := map[string]bool{}
	conn.SetReadDeadline(time.Now().Add(wait))
	buf := make([]byte, 9000)
	for {
		n, from, err := conn.ReadFrom(buf)
		if err != nil {
			return 0
		}
		if u, ok := from.(*net.UDPAddr); !ok || !u.IP.Equal(ip) {
			continue // another device on the network
		}
		instances, port := adbServiceInfo(buf[:n])
		if port != 0 {
			return port
		}
		for _, name := range instances {
			if !asked[name] {
				asked[name] = true
				ask(name, dnsSRV)
			}
		}
	}
}

// dnsQuery builds a DNS query for one record of name.
func dnsQuery(name string, qtype uint16) []byte {
	msg := make([]byte, 12, 512)
	msg[5] = 1 // one question
	for _, label := range strings.Split(name, ".") {
		msg = append(msg, byte(len(label)))
		msg = append(msg, label...)
	}
	msg = append(msg, 0)
	msg = binary.BigEndian.AppendUint16(msg, qtype)
	return binary.BigEndian.AppendUint16(msg, 1) // class IN
}

// adbServiceInfo reads a DNS reply. It returns the port of the first SRV
// record of an adbService instance. If the reply has no such record, it
// returns the instances that the PTR records of adbService name.
func adbServiceInfo(msg []byte) (instances []string, port int) {
	records, err := parseDNS(msg)
	if err != nil {
		return nil, 0
	}
	for _, r := range records {
		switch {
		case r.rtype == dnsSRV && len(r.data) >= 6 && hasSuffixFold(r.name, "."+adbService):
			if p := int(binary.BigEndian.Uint16(r.data[4:6])); p != 0 {
				return nil, p
			}
		case r.rtype == dnsPTR && strings.EqualFold(r.name, adbService):
			if name, _, err := readName(msg, r.off); err == nil {
				instances = append(instances, name)
			}
		}
	}
	return instances, 0
}

func hasSuffixFold(s, suffix string) bool {
	return len(s) >= len(suffix) && strings.EqualFold(s[len(s)-len(suffix):], suffix)
}

// dnsRecord is one resource record of a DNS message.
type dnsRecord struct {
	name  string
	rtype uint16
	data  []byte // the record data
	off   int    // offset of data in the message, to read a name in the data
}

var errBadDNS = errors.New("bad DNS message")

// parseDNS returns the records of a DNS reply: its answers, authority
// records and additional records. A query gives no records.
func parseDNS(msg []byte) ([]dnsRecord, error) {
	if len(msg) < 12 {
		return nil, errBadDNS
	}
	if msg[2]&0x80 == 0 {
		return nil, nil // a query, such as ad-mute's own
	}
	questions := int(binary.BigEndian.Uint16(msg[4:]))
	count := int(binary.BigEndian.Uint16(msg[6:])) +
		int(binary.BigEndian.Uint16(msg[8:])) +
		int(binary.BigEndian.Uint16(msg[10:]))
	off := 12
	for i := 0; i < questions; i++ {
		_, next, err := readName(msg, off)
		if err != nil || next+4 > len(msg) {
			return nil, errBadDNS
		}
		off = next + 4 // type and class
	}
	var records []dnsRecord
	for i := 0; i < count; i++ {
		name, next, err := readName(msg, off)
		if err != nil || next+10 > len(msg) {
			return nil, errBadDNS
		}
		size := int(binary.BigEndian.Uint16(msg[next+8:]))
		start := next + 10
		if start+size > len(msg) {
			return nil, errBadDNS
		}
		records = append(records, dnsRecord{
			name:  name,
			rtype: binary.BigEndian.Uint16(msg[next:]),
			data:  msg[start : start+size],
			off:   start,
		})
		off = start + size
	}
	return records, nil
}

// readName reads the DNS name at off, with no dot at the end. It returns the
// name and the offset after the name. A name can end in a pointer to a name
// earlier in the message.
func readName(msg []byte, off int) (string, int, error) {
	var labels []string
	end := -1 // the offset after the name, set at the first pointer
	for jumps := 0; ; {
		if off >= len(msg) {
			return "", 0, errBadDNS
		}
		n := int(msg[off])
		switch {
		case n == 0:
			if end < 0 {
				end = off + 1
			}
			return strings.Join(labels, "."), end, nil
		case n&0xc0 == 0xc0:
			if off+1 >= len(msg) {
				return "", 0, errBadDNS
			}
			if end < 0 {
				end = off + 2
			}
			if jumps++; jumps > 16 {
				return "", 0, errBadDNS // a pointer loop
			}
			off = int(binary.BigEndian.Uint16(msg[off:]) & 0x3fff)
		case n&0xc0 != 0:
			return "", 0, errBadDNS
		default:
			if off+1+n > len(msg) {
				return "", 0, errBadDNS
			}
			labels = append(labels, string(msg[off+1:off+1+n]))
			off += 1 + n
		}
	}
}
