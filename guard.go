package main

// Guard - fail2ban-like protection for SpyServer.
//
// It watches the client -> SpyServer direction of streaming connections
// (SYN/FIN/RST, ACKs and the first command) and applies the rules from
// ssmon.conf:
//   - reconnect: a new connection shortly after the previous one ended
//     (automatic reconnect after a kick, bots hammering the server); short
//     previous connections (server full) are ignored,
//   - client:    the HELLO client name contains no whitelisted part, or
//                the client sent something other than HELLO first,
//   - quota:     total connected time per IP within a sliding window,
//                checked only while the IP is connected,
//   - camp:      the same MHz (from directory reports) for too long.
// Each rule can be off, flag (event only) or ban. Automatic bans escalate:
// each one moves the IP a step up in ban_durations, and every ban_decay of
// quiet time after a ban ended moves it a step back down. Manual bans do not
// count, and unbanning resets the series. Bans are enforced by the Firewall
// (nftables).

import (
	"database/sql"
	"encoding/binary"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	spyCmdHello      = 0
	connIdleTimeout  = 60 * time.Second // no packet from the client = gone
	eventRepeatQuiet = 10 * time.Minute // same ip+rule event is not repeated sooner
)

type connKey struct {
	src   [4]byte
	sport uint16
}

type gconn struct {
	ip          string
	start, last time.Time
	helloDone   bool
	// Addresses as seen on the capture interface (after DNAT) and the next
	// sequence number the server expects from the client, for resetting
	// the connection when the IP gets banned.
	src, dst     [4]byte
	sport, dport uint16
	nextSeq      uint32
	seqKnown     bool
}

type span struct{ start, end time.Time }

type ipState struct {
	lastEnd   time.Time   // end of the most recent closed connection that lasted >= ReconnectMinSession
	fast      []time.Time // fast reconnects within ReconnectPeriod
	history   []span      // closed connections within QuotaWindow
	lastTouch time.Time
}

type Guard struct {
	mu      sync.Mutex
	cfg     *Config
	db      *sql.DB
	mon     *Monitor
	fw      Firewall
	fwReady bool
	conns   map[connKey]*gconn
	ips     map[string]*ipState
	quiet   map[string]time.Time // ip|rule -> last event
	camped  map[string]bool      // ip|since already reported
	banned  map[string]time.Time // active bans: ip -> expiry (zero = permanent)
}

func NewGuard(cfg *Config, mon *Monitor) *Guard {
	g := &Guard{
		cfg:    cfg,
		db:     mon.db,
		mon:    mon,
		conns:  map[connKey]*gconn{},
		ips:    map[string]*ipState{},
		quiet:  map[string]time.Time{},
		camped: map[string]bool{},
		banned: map[string]time.Time{},
	}
	for _, b := range g.activeBans(time.Now()) {
		g.banned[b.IP] = banExpiry(b.Expires)
	}
	g.setupFirewall()
	return g
}

// Reload swaps in a new configuration (SIGHUP).
func (g *Guard) Reload(cfg *Config) {
	g.mu.Lock()
	old := g.cfg
	g.cfg = cfg
	g.mu.Unlock()
	if old.Firewall != cfg.Firewall || old.BanPort != cfg.BanPort || !g.fwReady {
		g.setupFirewall()
	}
	log.Printf("guard: configuration reloaded (enabled=%v dry_run=%v firewall=%s)", cfg.GuardEnabled, cfg.DryRun, cfg.Firewall)
}

// Config returns the current configuration.
func (g *Guard) Config() *Config {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.cfg
}

// setupFirewall creates the ban table and restores active bans. It is only
// needed when bans can happen (guard enabled or admin login configured).
func (g *Guard) setupFirewall() {
	g.mu.Lock()
	cfg := g.cfg
	g.mu.Unlock()
	if !cfg.GuardEnabled && cfg.AdminPasswordHash == "" {
		return
	}
	fw := newFirewall(cfg.Firewall, cfg.BanPort)
	active := map[string]time.Duration{}
	now := time.Now()
	for _, b := range g.activeBans(now) {
		if b.Expires == 0 {
			active[b.IP] = 0
		} else {
			active[b.IP] = time.Until(time.Unix(int64(b.Expires), 0))
		}
	}
	if err := fw.Init(active); err != nil {
		log.Printf("guard: firewall init failed, bans will not be enforced: %v", err)
	} else {
		log.Printf("guard: firewall %s ready (ban port %d), %d active bans restored", cfg.Firewall, cfg.BanPort, len(active))
	}
	g.mu.Lock()
	g.fw, g.fwReady = fw, true
	g.mu.Unlock()
}

// Packet handles one client -> SpyServer packet.
func (g *Guard) Packet(ts time.Time, s tcpSegment) {
	g.mu.Lock()
	defer g.mu.Unlock()
	ip := net.IP(s.src[:]).String()
	if g.bannedNow(ip, ts) {
		return // the firewall drops it; do not count blocked attempts
	}
	key := connKey{s.src, s.sport}
	c := g.conns[key]
	st := g.state(ip, ts)

	switch {
	case s.flags&tcpSYN != 0 && s.flags&tcpACK == 0:
		if c != nil {
			c.last = ts // SYN retransmission
			break
		}
		// A connection of the same IP that went silent is over by now.
		for k, o := range g.conns {
			if o.ip == ip && ts.Sub(o.last) > 5*time.Second {
				g.closeConn(k, o, o.last)
			}
		}
		g.checkReconnect(ip, st, ts)
		c = &gconn{ip: ip, start: ts, last: ts}
		g.conns[key] = c
	case c == nil:
		// Mid-connection packet (ssmon started later): track it, but the
		// HELLO is gone, so do not judge the client.
		if s.flags&(tcpFIN|tcpRST) != 0 {
			return
		}
		c = &gconn{ip: ip, start: ts, last: ts, helloDone: true}
		g.conns[key] = c
	default:
		c.last = ts
	}
	c.src, c.dst, c.sport, c.dport = s.src, s.dst, s.sport, s.dport
	next := s.seq + uint32(len(s.payload))
	if s.flags&(tcpSYN|tcpFIN) != 0 {
		next++
	}
	if !c.seqKnown || int32(next-c.nextSeq) > 0 {
		c.nextSeq, c.seqKnown = next, true
	}

	if len(s.payload) > 0 && !c.helloDone {
		c.helloDone = true
		name, version, ok := parseHello(s.payload)
		display := name
		switch {
		case !ok:
			display = "(no HELLO)"
		case name == "":
			display = "(empty name)"
		}
		if version != "" {
			display += " · " + version
		}
		g.mon.SetClient(ip, display)
		if !ok || !g.cfg.ClientAllowed(name) {
			g.trigger(ip, "client", g.cfg.UnknownClientAction, fmt.Sprintf("client %q", display))
		}
	}

	if s.flags&(tcpFIN|tcpRST) != 0 {
		g.closeConn(key, c, ts)
	}
}

func (g *Guard) state(ip string, ts time.Time) *ipState {
	st := g.ips[ip]
	if st == nil {
		st = &ipState{}
		g.ips[ip] = st
	}
	st.lastTouch = ts
	return st
}

func (g *Guard) closeConn(k connKey, c *gconn, end time.Time) {
	delete(g.conns, k)
	st := g.state(c.ip, end)
	// Short connections (e.g. rejected because the server is full) do not
	// count as a session that a fast reconnect could follow.
	if end.Sub(c.start) >= g.cfg.ReconnectMinSession && end.After(st.lastEnd) {
		st.lastEnd = end
	}
	st.history = append(st.history, span{c.start, end})
}

func (g *Guard) checkReconnect(ip string, st *ipState, ts time.Time) {
	cfg := g.cfg
	if st.lastEnd.IsZero() {
		return
	}
	gap := ts.Sub(st.lastEnd)
	if gap < 0 || gap > cfg.ReconnectWindow {
		return
	}
	cut := ts.Add(-cfg.ReconnectPeriod)
	keep := st.fast[:0]
	for _, t := range st.fast {
		if t.After(cut) {
			keep = append(keep, t)
		}
	}
	st.fast = append(keep, ts)
	if len(st.fast) >= cfg.ReconnectCount {
		g.trigger(ip, "reconnect", cfg.ReconnectAction,
			fmt.Sprintf("reconnected %.1f s after disconnect (%d× in %s)", gap.Seconds(), len(st.fast), fmtDur(cfg.ReconnectPeriod)))
	}
}

// Tick runs the time-based rules; call it every few seconds.
func (g *Guard) Tick(now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	cfg := g.cfg

	for k, c := range g.conns {
		if now.Sub(c.last) > connIdleTimeout {
			g.closeConn(k, c, c.last)
		}
	}

	// Quota: closed connections plus open ones, clipped to the window.
	from := now.Add(-cfg.QuotaWindow)
	open := map[string]time.Duration{}
	for _, c := range g.conns {
		s := c.start
		if s.Before(from) {
			s = from
		}
		open[c.ip] += now.Sub(s)
	}
	for ip, st := range g.ips {
		keep := st.history[:0]
		var total time.Duration
		for _, sp := range st.history {
			if sp.end.Before(from) {
				continue
			}
			keep = append(keep, sp)
			s := sp.start
			if s.Before(from) {
				s = from
			}
			total += sp.end.Sub(s)
		}
		st.history = keep
		total += open[ip]
		// Only judge an IP that is connected right now. Otherwise an IP that
		// used up its quota would be banned again each time a ban expires,
		// without even trying to connect.
		if open[ip] > 0 && total > cfg.QuotaTime && !g.bannedNow(ip, now) {
			g.trigger(ip, "quota", cfg.QuotaAction,
				fmt.Sprintf("connected %s within %s (limit %s)", fmtDur(total), fmtDur(cfg.QuotaWindow), fmtDur(cfg.QuotaTime)))
		}
		if open[ip] == 0 && now.Sub(st.lastTouch) > 24*time.Hour {
			delete(g.ips, ip)
		}
	}

	// Camping: same MHz in the open session (from directory reports).
	if ip, mhz, since, ok := g.mon.CampInfo(); ok {
		held := now.Sub(time.Unix(0, int64(since*1e9)))
		k := fmt.Sprintf("%s|%.0f", ip, since)
		if held > cfg.CampTime && !g.camped[k] {
			g.camped[k] = true
			g.trigger(ip, "camp", cfg.CampAction, fmt.Sprintf("%d MHz for %s", mhz, fmtDur(held)))
		}
	}

	for k, t := range g.quiet {
		if now.Sub(t) > 24*time.Hour {
			delete(g.quiet, k)
		}
	}
}

// trigger applies a rule's action. Called with g.mu held.
func (g *Guard) trigger(ip, rule, action, detail string) {
	cfg := g.cfg
	if !cfg.GuardEnabled || action == actOff {
		return
	}
	now := time.Now()
	qk := ip + "|" + rule
	if t, ok := g.quiet[qk]; ok && now.Sub(t) < eventRepeatQuiet {
		return
	}
	g.quiet[qk] = now

	switch {
	case cfg.Whitelisted(ip):
		g.event(now, ip, rule, "whitelisted", detail)
	case action == actFlag:
		g.event(now, ip, rule, "flag", detail)
	case cfg.DryRun:
		_, d := g.nextBan(ip, now)
		g.event(now, ip, rule, "dry-run", detail+" → would ban for "+fmtBanDur(d))
	default:
		if g.bannedNow(ip, now) {
			return
		}
		level, d := g.nextBan(ip, now)
		if err := g.banLocked(ip, d, detail, rule, level); err != nil {
			log.Printf("guard: ban %s failed: %v", ip, err)
		}
	}
}

// banLevel returns the current step of ip in the escalation series
// (0 = clean): the step of its last automatic ban, minus one step for every
// BanDecay of quiet time since that ban ended. Manual bans and forgiven
// (unbanned) bans do not count. Called with g.mu held.
func (g *Guard) banLevel(ip string, now time.Time) int {
	var created, expires float64
	var level sql.NullInt64
	err := g.db.QueryRow(`SELECT created, coalesce(expires, 0), level FROM bans
	  WHERE ip = ? AND auto = 1 AND forgiven = 0 ORDER BY created DESC LIMIT 1`, ip).Scan(&created, &expires, &level)
	if err != nil {
		return 0
	}
	lvl := int(level.Int64)
	if !level.Valid || lvl < 1 {
		lvl = g.levelFromDuration(expires, created) // bans from before v1.2
	}
	if expires == 0 {
		return lvl // permanent: never decays
	}
	end := time.Unix(int64(expires), 0)
	if now.Before(end) || g.cfg.BanDecay <= 0 {
		return lvl
	}
	lvl -= int(now.Sub(end) / g.cfg.BanDecay)
	if lvl < 0 {
		lvl = 0
	}
	return lvl
}

// levelFromDuration guesses the step of a ban stored without one, from its
// length compared to ban_durations.
func (g *Guard) levelFromDuration(expires, created float64) int {
	ds := g.cfg.BanDurations
	if expires == 0 {
		for i, d := range ds {
			if d == 0 {
				return i + 1
			}
		}
		return len(ds)
	}
	length := time.Duration(expires-created) * time.Second
	for i, d := range ds {
		if d == 0 || d >= length-time.Second {
			return i + 1
		}
	}
	return len(ds)
}

// nextBan returns the step and length of the next automatic ban of ip.
// Called with g.mu held.
func (g *Guard) nextBan(ip string, now time.Time) (int, time.Duration) {
	ds := g.cfg.BanDurations
	lvl := g.banLevel(ip, now) + 1
	if lvl > len(ds) {
		lvl = len(ds)
	}
	return lvl, ds[lvl-1]
}

func fmtBanDur(d time.Duration) string {
	if d == 0 {
		return "permanent"
	}
	return fmtDur(d)
}

// fmtDur prints durations compactly: 45s, 12m, 1h30m, 2d.
func fmtDur(d time.Duration) string {
	switch {
	case d%(24*time.Hour) == 0:
		return fmt.Sprintf("%dd", d/(24*time.Hour))
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Round(time.Second).Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Round(time.Minute).Minutes()))
	}
	d = d.Round(time.Minute)
	if m := int(d.Minutes()) % 60; m != 0 {
		return fmt.Sprintf("%dh%dm", int(d.Hours()), m)
	}
	return fmt.Sprintf("%dh", int(d.Hours()))
}

// Ban bans ip manually (d = 0 means permanent).
func (g *Guard) Ban(ip string, d time.Duration, reason string) error {
	if net.ParseIP(ip).To4() == nil {
		return fmt.Errorf("invalid IPv4 address")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if reason == "" {
		reason = "manual"
	}
	return g.banLocked(ip, d, reason, "manual", 0)
}

// banLocked records and enforces a ban. level > 0 marks an automatic ban at
// that step of the escalation series; level 0 is a manual ban, which stays
// outside the series. Called with g.mu held.
func (g *Guard) banLocked(ip string, d time.Duration, reason, rule string, level int) error {
	now := time.Now()
	var expires any
	if d > 0 {
		expires = float64(now.Add(d).Unix())
	}
	// A new ban replaces an active one.
	g.db.Exec(`UPDATE bans SET lifted = ? WHERE ip = ? AND lifted IS NULL`, float64(now.Unix()), ip)
	var lvl any
	if level > 0 {
		lvl = level
	}
	if _, err := g.db.Exec(`INSERT INTO bans (ip, created, expires, reason, rule, auto, level) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		ip, float64(now.Unix()), expires, reason, rule, level > 0, lvl); err != nil {
		return err
	}
	tag := fmtBanDur(d)
	if level > 0 {
		tag += fmt.Sprintf(", step %d/%d", level, len(g.cfg.BanDurations))
	}
	g.event(now, ip, rule, "ban", reason+" ("+tag+")")
	if d > 0 {
		g.banned[ip] = now.Add(d)
	} else {
		g.banned[ip] = time.Time{}
	}
	// The firewall cuts the open connections; stop tracking them.
	var open []*gconn
	for k, c := range g.conns {
		if c.ip == ip {
			open = append(open, c)
			g.closeConn(k, c, now)
		}
	}
	if g.fw == nil {
		return fmt.Errorf("firewall not configured")
	}
	if err := g.fw.Ban(ip, d); err != nil {
		return err
	}
	// Dropping the client's packets is not enough: SpyServer would keep the
	// dead connection (and its client slot) until its TCP timeout. Reset it.
	if g.cfg.KillConnections && g.cfg.Firewall == "nft" {
		g.resetConns(ip, open)
	}
	return nil
}

// resetConns sends the server a RST for each open connection of ip.
func (g *Guard) resetConns(ip string, conns []*gconn) {
	n := 0
	for _, c := range conns {
		if !c.seqKnown {
			continue
		}
		var err error
		for i := 0; i < 2 && err == nil; i++ { // a duplicate does no harm
			err = sendTCPReset(c.src, c.dst, c.sport, c.dport, c.nextSeq)
		}
		if err != nil {
			log.Printf("guard: reset of %s:%d failed: %v", ip, c.sport, err)
			continue
		}
		n++
	}
	if n > 0 {
		log.Printf("guard: reset %d connection(s) of %s", n, ip)
	}
}

// Unban lifts all active bans of ip.
func (g *Guard) Unban(ip string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	g.db.Exec(`UPDATE bans SET lifted = ? WHERE ip = ? AND lifted IS NULL`, float64(now.Unix()), ip)
	// Unbanning also resets the escalation series of the IP.
	g.db.Exec(`UPDATE bans SET forgiven = 1 WHERE ip = ?`, ip)
	g.event(now, ip, "manual", "unban", "ban series reset")
	delete(g.banned, ip)
	delete(g.quiet, ip+"|reconnect")
	delete(g.quiet, ip+"|client")
	delete(g.quiet, ip+"|quota")
	if g.fw == nil {
		return fmt.Errorf("firewall not configured")
	}
	return g.fw.Unban(ip)
}

// bannedNow reports whether ip has an active ban. Called with g.mu held.
func (g *Guard) bannedNow(ip string, now time.Time) bool {
	exp, ok := g.banned[ip]
	if !ok {
		return false
	}
	if !exp.IsZero() && now.After(exp) {
		delete(g.banned, ip)
		return false
	}
	return true
}

func banExpiry(expires float64) time.Time {
	if expires == 0 {
		return time.Time{}
	}
	return time.Unix(int64(expires), 0)
}

func (g *Guard) event(now time.Time, ip, rule, action, detail string) {
	log.Printf("guard: %s %s [%s] %s", action, ip, rule, detail)
	if _, err := g.db.Exec(`INSERT INTO events (ts, ip, rule, action, detail) VALUES (?, ?, ?, ?, ?)`,
		float64(now.UnixNano())/1e9, ip, rule, action, detail); err != nil {
		log.Printf("guard: event: %v", err)
	}
}

// parseHello decodes a SpyServer HELLO command:
// header {uint32 command, uint32 body size}, body {uint32 protocol version,
// client name bytes}, all little endian.
func parseHello(p []byte) (name, version string, ok bool) {
	if len(p) < 12 || binary.LittleEndian.Uint32(p[0:4]) != spyCmdHello {
		return "", "", false
	}
	size := int(binary.LittleEndian.Uint32(p[4:8]))
	if size < 4 || size > 4096 {
		return "", "", false
	}
	body := p[8:]
	if len(body) > size {
		body = body[:size]
	}
	v := binary.LittleEndian.Uint32(body[0:4])
	version = fmt.Sprintf("%d.%d.%d", v>>24, (v>>16)&0xff, v&0xffff)
	name = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, string(body[4:]))
	if len(name) > 80 {
		name = name[:80]
	}
	return strings.TrimSpace(name), version, true
}

// ---- queries for the admin API ----

type BanRow struct {
	ID      int64   `json:"id"`
	IP      string  `json:"ip"`
	Created float64 `json:"created"`
	Expires float64 `json:"expires"` // 0 = permanent
	Lifted  float64 `json:"lifted"`  // 0 = not lifted
	Reason  string  `json:"reason"`
	Rule    string  `json:"rule"`
	Auto    bool    `json:"auto"`
	Active  bool    `json:"active"`
	CC      string  `json:"cc"`
	Org     string  `json:"org"`
	// Step of an automatic ban in ban_durations (0 for manual bans);
	// Steps = len(ban_durations). Forgiven = reset by an unban.
	Level    int  `json:"level"`
	Steps    int  `json:"steps"`
	Forgiven bool `json:"forgiven"`
	// Length of the next automatic ban of this IP (seconds, 0 = permanent);
	// only filled in for active bans.
	Next float64 `json:"next"`
}

func (g *Guard) activeBans(now time.Time) []BanRow {
	return g.queryBans(`lifted IS NULL AND (expires IS NULL OR expires > ?)`, 500, float64(now.Unix()))
}

// BanLists returns the active bans and the most recent inactive ones.
func (g *Guard) BanLists() (active, past []BanRow) {
	now := float64(time.Now().Unix())
	active = g.queryBans(`lifted IS NULL AND (expires IS NULL OR expires > ?)`, 500, now)
	past = g.queryBans(`NOT (lifted IS NULL AND (expires IS NULL OR expires > ?))`, 30, now)
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, list := range [][]BanRow{active, past} {
		for i := range list {
			b := &list[i]
			b.Steps = len(g.cfg.BanDurations)
			if b.Auto && b.Level < 1 {
				b.Level = g.levelFromDuration(b.Expires, b.Created)
			}
			if !b.Auto {
				b.Level = 0
			}
		}
	}
	for i := range active {
		_, d := g.nextBan(active[i].IP, time.Now())
		active[i].Next = d.Seconds()
	}
	return
}

func (g *Guard) queryBans(where string, limit int, args ...any) []BanRow {
	out := []BanRow{}
	now := float64(time.Now().Unix())
	rows, err := g.db.Query(`SELECT b.id, b.ip, b.created, coalesce(b.expires, 0), coalesce(b.lifted, 0),
	    coalesce(b.reason, ''), coalesce(b.rule, ''), b.auto, coalesce(b.level, 0), b.forgiven,
	    coalesce((SELECT cc FROM sessions WHERE ip = b.ip AND cc IS NOT NULL ORDER BY id DESC LIMIT 1), ''),
	    coalesce((SELECT org FROM sessions WHERE ip = b.ip AND org IS NOT NULL ORDER BY id DESC LIMIT 1), '')
	  FROM bans b WHERE `+where+` ORDER BY b.created DESC LIMIT `+fmt.Sprint(limit), args...)
	if err != nil {
		log.Printf("guard: bans query: %v", err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var b BanRow
		if rows.Scan(&b.ID, &b.IP, &b.Created, &b.Expires, &b.Lifted, &b.Reason, &b.Rule, &b.Auto, &b.Level, &b.Forgiven, &b.CC, &b.Org) == nil {
			b.Active = b.Lifted == 0 && (b.Expires == 0 || b.Expires > now)
			out = append(out, b)
		}
	}
	return out
}

type EventRow struct {
	TS     float64 `json:"ts"`
	IP     string  `json:"ip"`
	Rule   string  `json:"rule"`
	Action string  `json:"action"`
	Detail string  `json:"detail"`
}

func (g *Guard) Events(limit int) []EventRow {
	out := []EventRow{}
	rows, err := g.db.Query(`SELECT ts, ip, rule, action, coalesce(detail, '') FROM events ORDER BY ts DESC LIMIT ?`, limit)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var e EventRow
		if rows.Scan(&e.TS, &e.IP, &e.Rule, &e.Action, &e.Detail) == nil {
			out = append(out, e)
		}
	}
	return out
}
