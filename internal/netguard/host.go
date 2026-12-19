package netguard

import (
	"net/netip"
	"strconv"
	"strings"
)

// ValidHostHeader reports whether v is a valid non-empty HTTP Host header
// value: an ASCII host (hostname, canonical IPv4 literal without a trailing
// dot, or bracketed non-IPv4-mapped IPv6 literal without a zone) with an
// optional numeric port in 1–65535 without leading zeros.
func ValidHostHeader(v string) bool {
	if v == "" {
		return false
	}
	for i := 0; i < len(v); i++ {
		b := v[i]
		if b <= 0x20 || b >= 0x7f {
			return false
		}
	}
	var host, port string
	if strings.HasPrefix(v, "[") {
		end := strings.IndexByte(v, ']')
		if end < 0 {
			return false
		}
		literal := v[1:end]
		addr, err := netip.ParseAddr(literal)
		if err != nil || !addr.Is6() || addr.Is4In6() || addr.Zone() != "" {
			return false
		}
		rest := v[end+1:]
		if rest != "" {
			if !strings.HasPrefix(rest, ":") {
				return false
			}
			port = rest[1:]
			if !validHostPort(port) {
				return false
			}
		}
		return true
	}
	switch strings.Count(v, ":") {
	case 0:
		host = v
	case 1:
		var ok bool
		host, port, ok = strings.Cut(v, ":")
		if !ok || !validHostPort(port) {
			return false
		}
	default:
		return false
	}
	bare := strings.TrimSuffix(host, ".")
	if bare == "" || len(bare) > 253 {
		return false
	}
	labels := strings.Split(bare, ".")
	allNumeric := len(labels) == 4
	lastNumeric := false
	for idx, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		labelNumeric := true
		for i := 0; i < len(label); i++ {
			b := label[i]
			if b >= '0' && b <= '9' {
				continue
			}
			labelNumeric = false
			switch {
			case b >= 'A' && b <= 'Z',
				b >= 'a' && b <= 'z',
				b == '-', b == '_':
			default:
				return false
			}
		}
		if !labelNumeric {
			allNumeric = false
		}
		if idx == len(labels)-1 {
			lastNumeric = labelNumeric
		}
	}
	if allNumeric {
		if strings.HasSuffix(host, ".") {
			return false
		}
		for _, label := range labels {
			if len(label) > 1 && label[0] == '0' {
				return false
			}
			octet, err := strconv.Atoi(label)
			if err != nil || octet < 0 || octet > 255 {
				return false
			}
		}
	} else if lastNumeric {
		// Reject non-4-label all-numeric hosts and legacy IPv4 shorthands
		// such as 127.1, 127.0.1, 2130706433, 999.999.999, or 1.2.3.4.5.
		return false
	}
	return true
}

func validHostPort(port string) bool {
	if port == "" || (len(port) > 1 && port[0] == '0') {
		return false
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return false
		}
	}
	p, err := strconv.Atoi(port)
	return err == nil && p >= 1 && p <= 65535
}
