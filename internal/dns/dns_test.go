package dns

import (
	"net"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

// startServer starts a dns server on udp and tcp on the same port
func startServer(t *testing.T, handler dns.HandlerFunc) string {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	pc, err := net.ListenPacket("udp", l.Addr().String())
	require.NoError(t, err)

	for _, s := range []*dns.Server{{Listener: l, Handler: handler}, {PacketConn: pc, Handler: handler}} {
		started := make(chan struct{})
		s.NotifyStartedFunc = func() { close(started) }
		go func() { _ = s.ActivateAndServe() }()
		<-started
		t.Cleanup(func() { _ = s.Shutdown() })
	}
	return l.Addr().String()
}

func reply(t *testing.T, rcode int, records ...string) dns.HandlerFunc {
	t.Helper()
	rrs := make([]dns.RR, 0, len(records))
	for _, r := range records {
		rr, err := dns.NewRR(r)
		require.NoError(t, err)
		rrs = append(rrs, rr)
	}
	return func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetRcode(r, rcode)
		m.RecursionAvailable = true
		m.Answer = rrs
		_ = w.WriteMsg(m)
	}
}

func TestLookup(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		rcode   int
		records []string
		types   []string
		want    string
		wantErr string
	}{
		"sorted without ttl and duplicates": {
			records: []string{"example.com. 300 IN A 192.0.2.2", "example.com. 12 IN A 192.0.2.1", "example.com. 5 IN A 192.0.2.1"},
			types:   []string{"A"},
			want:    "A 192.0.2.1\nA 192.0.2.2",
		},
		"multiple types": {
			records: []string{
				`example.com. 300 IN TXT "v=spf1 -all"`,
				"example.com. 300 IN MX 10 mail.example.com.",
				`example.com. 300 IN CAA 0 issue "letsencrypt.org"`,
			},
			types: []string{"CAA", "MX", "NS", "TXT"},
			want:  "CAA 0 issue \"letsencrypt.org\"\nMX 10 mail.example.com.\nNS (no records)\nTXT \"v=spf1 -all\"",
		},
		"cname chain is ignored": {
			records: []string{"example.com. 300 IN CNAME cdn.example.net.", "cdn.example.net. 300 IN A 192.0.2.1"},
			types:   []string{"A"},
			want:    "A 192.0.2.1",
		},
		"nxdomain is no error": {
			rcode: dns.RcodeNameError,
			types: []string{"A"},
			want:  "A (domain does not exist)",
		},
		"servfail is an error": {
			rcode:   dns.RcodeServerFailure,
			types:   []string{"A"},
			wantErr: "SERVFAIL",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			c, err := NewClient(startServer(t, reply(t, tc.rcode, tc.records...)), time.Second)
			require.NoError(t, err)
			got, err := c.Lookup(t.Context(), "example.com", tc.types)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestLookup_TCPFallback(t *testing.T) {
	t.Parallel()

	full := reply(t, dns.RcodeSuccess, "example.com. 300 IN A 192.0.2.1")
	server := startServer(t, func(w dns.ResponseWriter, r *dns.Msg) {
		if w.RemoteAddr().Network() == "udp" {
			m := new(dns.Msg)
			m.SetReply(r)
			m.Truncated = true
			_ = w.WriteMsg(m)
			return
		}
		full(w, r)
	})
	c, err := NewClient(server, time.Second)
	require.NoError(t, err)
	got, err := c.Lookup(t.Context(), "example.com", []string{"A"})
	require.NoError(t, err)
	require.Equal(t, "A 192.0.2.1", got)
}

func TestLookup_LameServer(t *testing.T) {
	t.Parallel()

	server := startServer(t, func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		_ = w.WriteMsg(m)
	})
	c, err := NewClient(server, time.Second)
	require.NoError(t, err)
	_, err = c.Lookup(t.Context(), "example.com", []string{"A"})
	require.ErrorContains(t, err, "not authoritative")
}

func TestQuery_NextServerOnError(t *testing.T) {
	t.Parallel()

	bad := startServer(t, reply(t, dns.RcodeRefused))
	good := startServer(t, reply(t, dns.RcodeSuccess, "example.com. 300 IN A 192.0.2.1"))
	c, err := NewClient(bad, time.Second)
	require.NoError(t, err)
	resp, err := c.query(t.Context(), []string{bad, good}, "example.com", dns.TypeA)
	require.NoError(t, err)
	require.Len(t, resp.Answer, 1)
}

func TestNormalizeHost(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		want    string
		wantErr bool
	}{
		"Example.COM.":                 {want: "example.com"},
		"_dmarc.example.com":           {want: "_dmarc.example.com"},
		"0/25.2.0.192.in-addr.arpa":    {want: "0/25.2.0.192.in-addr.arpa"},
		"":                             {wantErr: true},
		".":                            {wantErr: true},
		"https://example.com":          {wantErr: true},
		"exa mple.com":                 {wantErr: true},
		"exämple.com":                  {wantErr: true},
		"a..b":                         {wantErr: true},
		strings.Repeat("a", 64) + ".a": {wantErr: true},
	}
	for host, tc := range tests {
		t.Run(host, func(t *testing.T) {
			t.Parallel()
			got, err := NormalizeHost(host)
			require.Equal(t, tc.wantErr, err != nil, "err: %v", err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestNormalizeServer(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		want    string
		wantErr bool
	}{
		"1.1.1.1":          {want: "1.1.1.1:53"},
		"1.1.1.1:5353":     {want: "1.1.1.1:5353"},
		"2606:4700::1111":  {want: "[2606:4700::1111]:53"},
		"[::1]":            {want: "[::1]:53"},
		"[::1]:5353":       {want: "[::1]:5353"},
		"dns.google":       {want: "dns.google:53"},
		"1.1.1.1:0":        {wantErr: true},
		"1.1.1.1:99999":    {wantErr: true},
		":53":              {wantErr: true},
		"https://dns.test": {wantErr: true},
	}
	for server, tc := range tests {
		t.Run(server, func(t *testing.T) {
			t.Parallel()
			got, err := NormalizeServer(server)
			require.Equal(t, tc.wantErr, err != nil, "err: %v", err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestNormalizeRecordTypes(t *testing.T) {
	t.Parallel()

	got, err := NormalizeRecordTypes([]string{"txt", "A", "MX", "a"})
	require.NoError(t, err)
	require.Equal(t, []string{"A", "MX", "TXT"}, got)

	for _, invalid := range [][]string{nil, {""}, {"ANY"}, {"AXFR"}, {"OPT"}, {"FOO"}} {
		_, err := NormalizeRecordTypes(invalid)
		require.Error(t, err, "%v", invalid)
	}
}
