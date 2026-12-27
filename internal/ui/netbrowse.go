package ui

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// netHost represents a device discovered on the local network.
type netHost struct {
	IP        string   // IPv4 address (e.g. "192.168.1.50")
	LocalName string   // mDNS .local hostname (e.g. "nas.local"), if available
	DNSName   string   // reverse DNS hostname (e.g. "nas.home.arpa"), if available
	Services  []string // discovered service tags (e.g. "SMB", "SSH", "Workstation")
	HasSMB    bool     // true if _smb._tcp advertised or TCP:445 open
}

// preferredAlias returns the friendliest label for SMB titles/bookmarks.
func (h netHost) preferredAlias() string {
	if h.LocalName != "" {
		return h.LocalName
	}
	if h.DNSName != "" {
		return h.DNSName
	}
	return h.IP
}

// netDiscoverFunc is the injectable LAN discovery function signature.
type netDiscoverFunc func(ctx context.Context, active bool, rep func(done, total int64)) ([]netHost, error)

// discoverNetwork discovers hosts on the local network.
// Passive mode (active == false): reads OS ARP cache, queries mDNS/DNS-SD
// (224.0.0.251:5353) for .local hosts/services, and resolves reverse DNS.
// Active mode (active == true): additionally probes TCP:445 across the
// local IPv4 /24 subnet(s) with bounded concurrency.
func discoverNetwork(ctx context.Context, active bool, rep func(done, total int64)) ([]netHost, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Step 1: OS ARP/neighbor cache (instant).
	arpHosts := readARPCache(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	extraIPs := make([]string, 0, len(arpHosts))
	for _, h := range arpHosts {
		extraIPs = append(extraIPs, h.IP)
	}

	// Step 2: Optional active /24 TCP:445 scan.
	var activeHosts []netHost
	if active {
		targets := localScanTargets()
		openIPs := probeSMBHosts(ctx, targets, rep)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for _, ip := range openIPs {
			activeHosts = append(activeHosts, netHost{
				IP:       ip,
				HasSMB:   true,
				Services: []string{"SMB"},
			})
			extraIPs = append(extraIPs, ip)
		}
	}

	// Step 3: mDNS / DNS-SD query (for _smb._tcp, _workstation._tcp, etc.,
	// plus reverse .local PTR lookups for ARP/scanned IPs).
	mdnsWindow := 1200 * time.Millisecond
	if active {
		mdnsWindow = 1000 * time.Millisecond
	}
	mdnsHosts := mdnsDiscover(ctx, uniqueStrings(extraIPs), mdnsWindow)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	merged := mergeNetHosts(arpHosts, activeHosts, mdnsHosts)

	// Step 4: Parallel reverse DNS lookup for all discovered IPs.
	enrichReverseDNS(ctx, merged, nil)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	sortNetHosts(merged)
	return merged, nil
}

// isUsableLANIP reports whether ipStr is a valid unicast non-loopback IPv4
// address suitable for display in the LAN browser.
func isUsableLANIP(ipStr string) bool {
	ip := net.ParseIP(strings.TrimSpace(ipStr))
	if ip == nil {
		return false
	}
	v4 := ip.To4()
	if v4 == nil {
		return false
	}
	if v4.IsLoopback() || v4.IsMulticast() || v4.IsUnspecified() || v4.IsLinkLocalMulticast() {
		return false
	}
	if v4[3] == 255 || v4[3] == 0 {
		return false
	}
	return true
}

// mergeNetHosts deduplicates and merges host records by IPv4 address.
func mergeNetHosts(groups ...[]netHost) []netHost {
	byIP := make(map[string]*netHost)
	for _, grp := range groups {
		for _, h := range grp {
			ip := strings.TrimSpace(h.IP)
			if !isUsableLANIP(ip) {
				continue
			}
			cur, ok := byIP[ip]
			if !ok {
				cp := netHost{IP: ip}
				byIP[ip] = &cp
				cur = &cp
			}
			if cur.LocalName == "" && h.LocalName != "" {
				cur.LocalName = normalizeHostLabel(h.LocalName)
			}
			if cur.DNSName == "" && h.DNSName != "" {
				cur.DNSName = normalizeHostLabel(h.DNSName)
			}
			if h.HasSMB {
				cur.HasSMB = true
			}
			for _, svc := range h.Services {
				if svc != "" && !containsFold(cur.Services, svc) {
					cur.Services = append(cur.Services, svc)
				}
			}
		}
	}

	out := make([]netHost, 0, len(byIP))
	for _, h := range byIP {
		if h.HasSMB && !containsFold(h.Services, "SMB") {
			h.Services = append([]string{"SMB"}, h.Services...)
		}
		if h.DNSName != "" && strings.EqualFold(h.DNSName, h.LocalName) {
			h.DNSName = ""
		}
		sort.Strings(h.Services)
		out = append(out, *h)
	}
	sortNetHosts(out)
	return out
}

// sortNetHosts orders SMB-capable hosts first, then by numerical IPv4.
func sortNetHosts(hosts []netHost) {
	sort.SliceStable(hosts, func(i, j int) bool {
		if hosts[i].HasSMB != hosts[j].HasSMB {
			return hosts[i].HasSMB
		}
		return compareIPv4(hosts[i].IP, hosts[j].IP) < 0
	})
}

func compareIPv4(a, b string) int {
	ipa := net.ParseIP(a).To4()
	ipb := net.ParseIP(b).To4()
	if ipa == nil || ipb == nil {
		return strings.Compare(a, b)
	}
	return bytes.Compare(ipa, ipb)
}

func normalizeHostLabel(name string) string {
	return strings.TrimSuffix(strings.TrimSpace(name), ".")
}

func containsFold(list []string, target string) bool {
	for _, s := range list {
		if strings.EqualFold(s, target) {
			return true
		}
	}
	return false
}

func uniqueStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// readARPCache reads active neighbor IPv4 entries from the host OS.
func readARPCache(ctx context.Context) []netHost {
	switch runtime.GOOS {
	case "linux":
		f, err := os.Open("/proc/net/arp")
		if err != nil {
			return nil
		}
		defer f.Close()
		return parseLinuxARP(f)
	case "darwin":
		cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		out, err := exec.CommandContext(cctx, "arp", "-an").Output()
		if err != nil {
			return nil
		}
		return parseDarwinARP(bytes.NewReader(out))
	default:
		return nil
	}
}

// parseLinuxARP parses /proc/net/arp rows, ignoring incomplete entries.
func parseLinuxARP(r io.Reader) []netHost {
	var hosts []netHost
	sc := bufio.NewScanner(r)
	first := true
	for sc.Scan() {
		if first {
			first = false
			continue // skip header
		}
		fields := strings.Fields(sc.Text())
		if len(fields) < 4 {
			continue
		}
		ip, flags, mac := fields[0], fields[2], fields[3]
		if flags == "0x0" || mac == "00:00:00:00:00:00" {
			continue
		}
		if !isUsableLANIP(ip) {
			continue
		}
		hosts = append(hosts, netHost{IP: ip})
	}
	return hosts
}

// parseDarwinARP parses macOS `arp -an` output lines like:
//
//	nas.local (192.168.1.50) at aa:bb:cc:dd:ee:ff on en0 ifscope [ethernet]
//	? (192.168.1.1) at 11:22:33:44:55:66 on en0 ifscope [ethernet]
func parseDarwinARP(r io.Reader) []netHost {
	var hosts []netHost
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.Contains(line, "(incomplete)") {
			continue
		}
		openParen := strings.IndexByte(line, '(')
		closeParen := strings.IndexByte(line, ')')
		if openParen < 0 || closeParen <= openParen+1 {
			continue
		}
		ip := strings.TrimSpace(line[openParen+1 : closeParen])
		if !isUsableLANIP(ip) {
			continue
		}
		h := netHost{IP: ip}
		name := normalizeHostLabel(line[:openParen])
		if name != "" && name != "?" {
			if strings.HasSuffix(strings.ToLower(name), ".local") {
				h.LocalName = name
			} else {
				h.DNSName = name
			}
		}
		hosts = append(hosts, h)
	}
	return hosts
}

// localScanTargets enumerates host IPv4 addresses on active local
// non-loopback subnets, clamping masks wider than /24 to the local /24
// around the interface's IP so scans stay fast and bounded (<=254/iface).
func localScanTargets() []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			v4 := ipNet.IP.To4()
			if v4 == nil || v4.IsLoopback() || v4.IsLinkLocalUnicast() {
				continue
			}
			for _, ip := range subnetScanIPs(ipNet, v4) {
				if !seen[ip] {
					seen[ip] = true
					out = append(out, ip)
				}
			}
		}
	}
	return out
}

// subnetScanIPs returns the candidate peer host IPv4 strings in ipNet
// (capped to a /24 around selfIP), excluding network, broadcast, and self.
func subnetScanIPs(ipNet *net.IPNet, selfIP net.IP) []string {
	v4 := selfIP.To4()
	if v4 == nil {
		return nil
	}
	ones, bits := ipNet.Mask.Size()
	if bits != 32 || ones <= 0 || ones >= 31 {
		return nil
	}
	effMask := ipNet.Mask
	if ones < 24 {
		effMask = net.CIDRMask(24, 32)
		ones = 24
	}
	ipUint := binary.BigEndian.Uint32(v4)
	maskUint := binary.BigEndian.Uint32(effMask)
	netUint := ipUint & maskUint
	bcastUint := netUint | ^maskUint

	if bcastUint <= netUint+1 {
		return nil
	}
	out := make([]string, 0, int(bcastUint-netUint-1))
	var buf [4]byte
	for cur := netUint + 1; cur < bcastUint; cur++ {
		if cur == ipUint {
			continue
		}
		binary.BigEndian.PutUint32(buf[:], cur)
		out = append(out, net.IP(buf[:]).String())
	}
	return out
}

// probeSMBHosts runs a bounded parallel TCP:445 probe across ips and
// returns the subset that accept connections.
func probeSMBHosts(ctx context.Context, ips []string, rep func(done, total int64)) []string {
	total := int64(len(ips))
	if total == 0 {
		return nil
	}
	if rep != nil {
		rep(0, total)
	}

	const maxWorkers = 64
	workers := min(maxWorkers, len(ips))
	jobs := make(chan string, workers)

	var (
		mu      sync.Mutex
		openIPs []string
		done    atomic.Int64
		wg      sync.WaitGroup
	)

	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ip := range jobs {
				if ctx.Err() != nil {
					return
				}
				d := net.Dialer{Timeout: 300 * time.Millisecond}
				conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip, "445"))
				if err == nil {
					_ = conn.Close()
					mu.Lock()
					openIPs = append(openIPs, ip)
					mu.Unlock()
				}
				n := done.Add(1)
				if rep != nil && (n%8 == 0 || n == total) {
					rep(n, total)
				}
			}
		}()
	}

	for _, ip := range ips {
		select {
		case jobs <- ip:
		case <-ctx.Done():
			close(jobs)
			wg.Wait()
			return openIPs
		}
	}
	close(jobs)
	wg.Wait()
	return openIPs
}

// enrichReverseDNS populates DNSName (or LocalName if the resolver
// returns a .local name) for each host in parallel with short timeouts.
func enrichReverseDNS(ctx context.Context, hosts []netHost, lookup func(context.Context, string) ([]string, error)) {
	if len(hosts) == 0 {
		return
	}
	if lookup == nil {
		lookup = net.DefaultResolver.LookupAddr
	}
	const maxWorkers = 16
	workers := min(maxWorkers, len(hosts))
	jobs := make(chan int, workers)
	var wg sync.WaitGroup

	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if ctx.Err() != nil {
					return
				}
				lctx, cancel := context.WithTimeout(ctx, 600*time.Millisecond)
				names, err := lookup(lctx, hosts[idx].IP)
				cancel()
				if err != nil || len(names) == 0 {
					continue
				}
				for _, raw := range names {
					name := normalizeHostLabel(raw)
					if name == "" {
						continue
					}
					if strings.HasSuffix(strings.ToLower(name), ".local") {
						if hosts[idx].LocalName == "" {
							hosts[idx].LocalName = name
						}
					} else if hosts[idx].DNSName == "" {
						hosts[idx].DNSName = name
					}
				}
			}
		}()
	}

	for i := range hosts {
		select {
		case jobs <- i:
		case <-ctx.Done():
			close(jobs)
			wg.Wait()
			return
		}
	}
	close(jobs)
	wg.Wait()
}

// --- Pure-Go mDNS / DNS-SD (RFC 1035 / RFC 6762) ---

const (
	dnsTypeA   uint16 = 1
	dnsTypePTR uint16 = 12
	dnsTypeSRV uint16 = 33
)

type mdnsRecord struct {
	Name   string
	Type   uint16
	Target string // PTR or SRV target hostname
	IP     string // A record IPv4
}

// buildMDNSQuery encodes a single-question mDNS query packet.
// Setting unicastResp sets the RFC 6762 QU bit (0x8000) so responders
// reply directly to our unprivileged ephemeral UDP port.
func buildMDNSQuery(qname string, qtype uint16, unicastResp bool) []byte {
	var buf bytes.Buffer
	// DNS Header: ID=0, Flags=0, QDCOUNT=1, AN/NS/AR=0.
	var hdr [12]byte
	binary.BigEndian.PutUint16(hdr[4:6], 1)
	buf.Write(hdr[:])

	for _, lbl := range strings.Split(strings.TrimSuffix(qname, "."), ".") {
		if lbl == "" || len(lbl) > 63 {
			continue
		}
		buf.WriteByte(byte(len(lbl)))
		buf.WriteString(lbl)
	}
	buf.WriteByte(0)

	qclass := uint16(1) // IN
	if unicastResp {
		qclass |= 0x8000 // QU bit
	}
	var tail [4]byte
	binary.BigEndian.PutUint16(tail[0:2], qtype)
	binary.BigEndian.PutUint16(tail[2:4], qclass)
	buf.Write(tail[:])
	return buf.Bytes()
}

// parseMDNSPacket decodes A, PTR, and SRV records from an mDNS response
// packet (Answer, Authority, and Additional sections).
func parseMDNSPacket(pkt []byte) []mdnsRecord {
	if len(pkt) < 12 {
		return nil
	}
	qdCount := int(binary.BigEndian.Uint16(pkt[4:6]))
	anCount := int(binary.BigEndian.Uint16(pkt[6:8]))
	nsCount := int(binary.BigEndian.Uint16(pkt[8:10]))
	arCount := int(binary.BigEndian.Uint16(pkt[10:12]))

	off := 12
	for range qdCount {
		_, next, ok := decodeDNSName(pkt, off)
		if !ok || next+4 > len(pkt) {
			return nil
		}
		off = next + 4
	}

	totalRR := anCount + nsCount + arCount
	records := make([]mdnsRecord, 0, totalRR)
	for range totalRR {
		name, next, ok := decodeDNSName(pkt, off)
		if !ok || next+10 > len(pkt) {
			break
		}
		rtype := binary.BigEndian.Uint16(pkt[next : next+2])
		rdlen := int(binary.BigEndian.Uint16(pkt[next+8 : next+10]))
		rdataOff := next + 10
		if rdataOff+rdlen > len(pkt) {
			break
		}
		off = rdataOff + rdlen

		switch rtype {
		case dnsTypeA:
			if rdlen == 4 {
				ip := net.IPv4(pkt[rdataOff], pkt[rdataOff+1], pkt[rdataOff+2], pkt[rdataOff+3]).String()
				records = append(records, mdnsRecord{Name: name, Type: dnsTypeA, IP: ip})
			}
		case dnsTypePTR:
			if tgt, _, ok := decodeDNSName(pkt, rdataOff); ok && tgt != "" {
				records = append(records, mdnsRecord{Name: name, Type: dnsTypePTR, Target: tgt})
			}
		case dnsTypeSRV:
			if rdlen >= 6 {
				if tgt, _, ok := decodeDNSName(pkt, rdataOff+6); ok && tgt != "" {
					records = append(records, mdnsRecord{Name: name, Type: dnsTypeSRV, Target: tgt})
				}
			}
		}
	}
	return records
}

// decodeDNSName decodes a compressed RFC 1035 domain name starting at off.
func decodeDNSName(pkt []byte, off int) (string, int, bool) {
	var labels []string
	cur := off
	endOff := off
	jumped := false

	for hops := 0; hops < 64; hops++ {
		if cur >= len(pkt) {
			return "", 0, false
		}
		b := pkt[cur]
		if b == 0 {
			if !jumped {
				endOff = cur + 1
			}
			return strings.Join(labels, "."), endOff, true
		}
		if b&0xC0 == 0xC0 {
			if cur+1 >= len(pkt) {
				return "", 0, false
			}
			ptr := int(b&0x3F)<<8 | int(pkt[cur+1])
			if ptr >= len(pkt) {
				return "", 0, false
			}
			if !jumped {
				endOff = cur + 2
				jumped = true
			}
			cur = ptr
			continue
		}
		lblLen := int(b)
		if cur+1+lblLen > len(pkt) {
			return "", 0, false
		}
		labels = append(labels, string(pkt[cur+1:cur+1+lblLen]))
		cur += 1 + lblLen
	}
	return "", 0, false
}

// ipv4ToReverseARPA converts "192.168.1.50" -> "50.1.168.192.in-addr.arpa".
func ipv4ToReverseARPA(ipStr string) string {
	v4 := net.ParseIP(ipStr).To4()
	if v4 == nil {
		return ""
	}
	return fmt.Sprintf("%d.%d.%d.%d.in-addr.arpa", v4[3], v4[2], v4[1], v4[0])
}

// reverseARPAToIPv4 converts "50.1.168.192.in-addr.arpa" -> "192.168.1.50".
func reverseARPAToIPv4(name string) string {
	low := strings.ToLower(normalizeHostLabel(name))
	const suffix = ".in-addr.arpa"
	if !strings.HasSuffix(low, suffix) {
		return ""
	}
	parts := strings.Split(strings.TrimSuffix(low, suffix), ".")
	if len(parts) != 4 {
		return ""
	}
	var oct [4]byte
	for i := 0; i < 4; i++ {
		v, err := strconv.Atoi(parts[3-i])
		if err != nil || v < 0 || v > 255 {
			return ""
		}
		oct[i] = byte(v)
	}
	return net.IPv4(oct[0], oct[1], oct[2], oct[3]).String()
}

// mdnsDiscover sends unicast-response DNS-SD queries to 224.0.0.251:5353
// and collects discovered LAN hosts with their .local names and services.
func mdnsDiscover(ctx context.Context, extraIPs []string, window time.Duration) []netHost {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return nil
	}
	defer conn.Close()

	// Unblock ReadFromUDP immediately on ctx cancellation.
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()
	defer close(done)

	mcastDst := &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}
	serviceQueries := []string{
		"_smb._tcp.local",
		"_workstation._tcp.local",
		"_device-info._tcp.local",
		"_sftp-ssh._tcp.local",
		"_ssh._tcp.local",
		"_services._dns-sd._udp.local",
	}
	for _, q := range serviceQueries {
		_, _ = conn.WriteToUDP(buildMDNSQuery(q, dnsTypePTR, true), mcastDst)
	}
	for _, ip := range extraIPs {
		if arpa := ipv4ToReverseARPA(ip); arpa != "" {
			_, _ = conn.WriteToUDP(buildMDNSQuery(arpa, dnsTypePTR, true), mcastDst)
		}
	}

	var allRecords []mdnsRecord
	queriedTargets := make(map[string]bool)
	deadline := time.Now().Add(window)
	buf := make([]byte, 4096)

	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			break
		}
		_ = conn.SetReadDeadline(deadline)
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			break
		}
		recs := parseMDNSPacket(buf[:n])
		if len(recs) == 0 {
			continue
		}
		allRecords = append(allRecords, recs...)

		// Follow up on newly seen SRV targets or service instances to
		// fetch their A records if not included in the Additional section.
		for _, r := range recs {
			if r.Type == dnsTypeSRV && r.Target != "" {
				key := strings.ToLower(r.Target)
				if !queriedTargets[key] {
					queriedTargets[key] = true
					_, _ = conn.WriteToUDP(buildMDNSQuery(r.Target, dnsTypeA, true), mcastDst)
				}
			} else if r.Type == dnsTypePTR && strings.Contains(strings.ToLower(r.Target), "._smb._tcp.local") {
				key := strings.ToLower(r.Target)
				if !queriedTargets[key] {
					queriedTargets[key] = true
					_, _ = conn.WriteToUDP(buildMDNSQuery(r.Target, dnsTypeSRV, true), mcastDst)
				}
			}
		}
	}

	return correlateMDNSRecords(allRecords)
}

// correlateMDNSRecords stitches PTR, SRV, and A records into netHost entries.
func correlateMDNSRecords(records []mdnsRecord) []netHost {
	hostToIP := make(map[string]string)    // lower(name.local) -> IPv4
	hostDisplay := make(map[string]string) // lower(name.local) -> original casing
	ipToLocal := make(map[string]string)   // IPv4 -> name.local
	instToHost := make(map[string]string)  // lower(instance) -> lower(target.local)
	hostSvcs := make(map[string][]string)  // lower(name.local) -> services
	hostSMB := make(map[string]bool)       // lower(name.local) -> true

	addSvc := func(hostKey, svc string) {
		if hostKey == "" || svc == "" {
			return
		}
		if !containsFold(hostSvcs[hostKey], svc) {
			hostSvcs[hostKey] = append(hostSvcs[hostKey], svc)
		}
		if svc == "SMB" {
			hostSMB[hostKey] = true
		}
	}

	// Pass 1: A records, reverse in-addr.arpa PTR records, and SRV records.
	for _, r := range records {
		switch r.Type {
		case dnsTypeA:
			if !isUsableLANIP(r.IP) {
				continue
			}
			name := normalizeHostLabel(r.Name)
			key := strings.ToLower(name)
			hostToIP[key] = r.IP
			if hostDisplay[key] == "" {
				hostDisplay[key] = name
			}
			if ipToLocal[r.IP] == "" && strings.HasSuffix(key, ".local") {
				ipToLocal[r.IP] = name
			}
		case dnsTypePTR:
			if ip := reverseARPAToIPv4(r.Name); ip != "" && isUsableLANIP(ip) {
				tgt := normalizeHostLabel(r.Target)
				if strings.HasSuffix(strings.ToLower(tgt), ".local") {
					ipToLocal[ip] = tgt
					key := strings.ToLower(tgt)
					hostToIP[key] = ip
					if hostDisplay[key] == "" {
						hostDisplay[key] = tgt
					}
				}
			}
		case dnsTypeSRV:
			instKey := strings.ToLower(normalizeHostLabel(r.Name))
			tgt := normalizeHostLabel(r.Target)
			tgtKey := strings.ToLower(tgt)
			instToHost[instKey] = tgtKey
			if hostDisplay[tgtKey] == "" {
				hostDisplay[tgtKey] = tgt
			}
			if svc := mdnsServiceTag(instKey); svc != "" {
				addSvc(tgtKey, svc)
			}
		}
	}

	// Pass 2: PTR records mapping service types to instances.
	for _, r := range records {
		if r.Type != dnsTypePTR {
			continue
		}
		svc := mdnsServiceTag(strings.ToLower(r.Name))
		if svc == "" {
			continue
		}
		instKey := strings.ToLower(normalizeHostLabel(r.Target))
		if tgtKey, ok := instToHost[instKey]; ok {
			addSvc(tgtKey, svc)
		}
	}

	var out []netHost
	for key, ip := range hostToIP {
		if !isUsableLANIP(ip) {
			continue
		}
		localName := hostDisplay[key]
		if !strings.HasSuffix(strings.ToLower(localName), ".local") {
			localName = ipToLocal[ip]
		}
		out = append(out, netHost{
			IP:        ip,
			LocalName: localName,
			Services:  hostSvcs[key],
			HasSMB:    hostSMB[key],
		})
	}
	for ip, localName := range ipToLocal {
		out = append(out, netHost{
			IP:        ip,
			LocalName: localName,
		})
	}
	return mergeNetHosts(out)
}

func mdnsServiceTag(name string) string {
	switch {
	case strings.Contains(name, "_smb._tcp"):
		return "SMB"
	case strings.Contains(name, "_sftp-ssh._tcp"), strings.Contains(name, "_ssh._tcp"):
		return "SSH"
	case strings.Contains(name, "_workstation._tcp"):
		return "Workstation"
	case strings.Contains(name, "_device-info._tcp"):
		return "Device"
	default:
		return ""
	}
}
