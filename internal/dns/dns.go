// Package dns queries DNS records and renders them in a stable text form that can be compared between runs.
package dns

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/miekg/dns"
)

const (
	defaultPort = "53"
	resolvConf  = "/etc/resolv.conf"
	// maxQueryTimeout limits a single query, so a dead nameserver does not block for the
	// whole (usually much longer) http timeout before the next one is tried
	maxQueryTimeout = 5 * time.Second
	// ednsUDPSize is the recommended size to avoid ip fragmentation, see https://www.dnsflagday.net/2020/
	ednsUDPSize = 1232
)

type Client struct {
	server  string
	timeout time.Duration
}

// NewClient returns a client that sends all queries to server (as returned by NormalizeServer).
// If server is empty the nameservers from /etc/resolv.conf are used.
func NewClient(server string, timeout time.Duration) (*Client, error) {
	if timeout <= 0 || timeout > maxQueryTimeout {
		timeout = maxQueryTimeout
	}
	c := &Client{
		server:  server,
		timeout: timeout,
	}
	// fail early if there is no usable nameserver
	if _, err := c.nameservers(); err != nil {
		return nil, err
	}
	return c, nil
}

// NormalizeHost validates a hostname and returns it in lowercase and without the trailing dot
func NormalizeHost(host string) (string, error) {
	for _, r := range host {
		if r <= ' ' || r > '~' {
			return "", fmt.Errorf("invalid dns host %q: only printable ascii characters are allowed, use punycode for international domains", host)
		}
	}
	if strings.ContainsAny(host, ":?#") {
		return "", fmt.Errorf("invalid dns host %q: must be a plain hostname and not a url", host)
	}
	if _, ok := dns.IsDomainName(host); !ok || strings.Trim(host, ".") == "" {
		return "", fmt.Errorf("invalid dns host %q", host)
	}
	return strings.ToLower(strings.TrimSuffix(host, ".")), nil
}

// NormalizeServer validates a nameserver and adds the default port if none is given
func NormalizeServer(server string) (string, error) {
	host, port, err := net.SplitHostPort(server)
	if err != nil {
		// no port supplied
		host = strings.TrimSuffix(strings.TrimPrefix(server, "["), "]")
		port = defaultPort
	}
	if net.ParseIP(host) == nil {
		if _, ok := dns.IsDomainName(host); !ok || strings.ContainsAny(host, ":/ ") {
			return "", fmt.Errorf("invalid dns server %q", server)
		}
	}
	if p, err := strconv.ParseUint(port, 10, 16); err != nil || p == 0 {
		return "", fmt.Errorf("invalid port in dns server %q", server)
	}
	return net.JoinHostPort(host, port), nil
}

// NormalizeRecordTypes validates the record types and returns them uppercased, sorted and without duplicates
func NormalizeRecordTypes(recordTypes []string) ([]string, error) {
	if len(recordTypes) == 0 {
		return nil, errors.New("at least one dns record type is required")
	}
	ret := make([]string, 0, len(recordTypes))
	for _, t := range recordTypes {
		t = strings.ToUpper(t)
		if _, err := parseRecordType(t); err != nil {
			return nil, err
		}
		ret = append(ret, t)
	}
	slices.Sort(ret)
	return slices.Compact(ret), nil
}

func parseRecordType(recordType string) (uint16, error) {
	t, ok := dns.StringToType[recordType]
	// 128-255 are meta types like ANY and AXFR (RFC 6895), these and OPT are no real records
	if !ok || t == dns.TypeNone || t == dns.TypeOPT || t == dns.TypeReserved || (t >= 128 && t <= 255) {
		return 0, fmt.Errorf("unsupported dns record type %q", recordType)
	}
	return t, nil
}

// Lookup queries all record types for the host and returns one line per record.
// The lines are sorted and do not contain the TTL, as the order of the records and
// the TTL change between queries without the records being changed.
// Missing records are no error but part of the output so changes from and to it are detected.
func (c *Client) Lookup(ctx context.Context, host string, recordTypes []string) (string, error) {
	servers, err := c.nameservers()
	if err != nil {
		return "", err
	}

	var lines []string
	for _, recordType := range recordTypes {
		t, err := parseRecordType(recordType)
		if err != nil {
			return "", err
		}
		resp, err := c.query(ctx, servers, host, t)
		if err != nil {
			return "", fmt.Errorf("could not query %s records for %s: %w", recordType, host, err)
		}
		lines = append(lines, formatResponse(resp, recordType, t)...)
	}
	return strings.Join(lines, "\n"), nil
}

func formatResponse(resp *dns.Msg, recordType string, t uint16) []string {
	if resp.Rcode == dns.RcodeNameError {
		return []string{recordType + " (domain does not exist)"}
	}
	var lines []string
	for _, rr := range resp.Answer {
		// the answer can also contain the CNAME chain, only use what was asked for
		if rr.Header().Rrtype != t {
			continue
		}
		value := strings.TrimPrefix(rr.String(), rr.Header().String())
		lines = append(lines, fmt.Sprintf("%s %s", recordType, value))
	}
	if len(lines) == 0 {
		return []string{recordType + " (no records)"}
	}
	slices.Sort(lines)
	return slices.Compact(lines)
}

// query returns the first usable response from the servers
func (c *Client) query(ctx context.Context, servers []string, host string, t uint16) (*dns.Msg, error) {
	var errs []error
	for _, server := range servers {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		resp, err := c.exchange(ctx, server, host, t)
		if err != nil {
			errs = append(errs, fmt.Errorf("server %s: %w", server, err))
			continue
		}
		return resp, nil
	}
	return nil, errors.Join(errs...)
}

func (c *Client) exchange(ctx context.Context, server, host string, t uint16) (*dns.Msg, error) {
	msg := new(dns.Msg)
	msg.SetQuestion(dns.Fqdn(host), t)
	msg.SetEdns0(ednsUDPSize, false)

	client := dns.Client{Net: "udp", Timeout: c.timeout}
	resp, _, err := client.ExchangeContext(ctx, msg, server)
	if err != nil {
		return nil, err
	}
	if resp.Truncated {
		// response is too big for udp
		client.Net = "tcp"
		resp, _, err = client.ExchangeContext(ctx, msg, server)
		if err != nil {
			return nil, err
		}
		if resp.Truncated {
			return nil, errors.New("got a truncated response over tcp")
		}
	}

	switch resp.Rcode {
	case dns.RcodeNameError:
		return resp, nil
	case dns.RcodeSuccess:
		// a server that neither knows the zone nor resolves it for us. This must not be treated as "no records"
		if len(resp.Answer) == 0 && !resp.Authoritative && !resp.RecursionAvailable {
			return nil, errors.New("server is not authoritative and does not support recursion")
		}
		return resp, nil
	default:
		rcode, ok := dns.RcodeToString[resp.Rcode]
		if !ok {
			rcode = strconv.Itoa(resp.Rcode)
		}
		return nil, fmt.Errorf("got response code %s", rcode)
	}
}

// nameservers is evaluated on every lookup as the system config can change while we are running
func (c *Client) nameservers() ([]string, error) {
	if c.server != "" {
		return []string{c.server}, nil
	}
	conf, err := dns.ClientConfigFromFile(resolvConf)
	if err != nil {
		return nil, fmt.Errorf("could not read system nameservers, please configure a dns server: %w", err)
	}
	if len(conf.Servers) == 0 {
		return nil, fmt.Errorf("no nameservers found in %s, please configure a dns server", resolvConf)
	}
	servers := make([]string, 0, len(conf.Servers))
	for _, s := range conf.Servers {
		servers = append(servers, net.JoinHostPort(s, conf.Port))
	}
	return servers, nil
}
