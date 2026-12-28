package plan

import (
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

// Record is the data of one record in a form that compares with ==, whatever
// spelling a plan, the Designate API, or a nameserver gave it. Which fields are
// set depends on the type: Addr for A and AAAA, Text for TXT, Host for CNAME,
// Host and Priority for MX, and all but Addr and Text for SRV.
type Record struct {
	Addr     netip.Addr
	Host     string
	Text     string
	Priority uint16
	Weight   uint16
	Port     uint16
}

// Limits of a DNS name. They are Designate's.
const (
	maxNameLength  = 254 // with the trailing dot
	maxLabelLength = 63
)

// maxTextLength is the longest string a TXT record holds.
const maxTextLength = 255

// ParseRecord parses value, one record of type typ as Designate writes it. It
// lower-cases host names and removes the quotes around a TXT value. It refuses a
// type that is not in Types and a value that does not fit its type.
func ParseRecord(typ, value string) (Record, error) {
	r, err := parseRecord(typ, value)
	if err != nil {
		return Record{}, fmt.Errorf("%s record %q: %w", typ, value, err)
	}
	return r, nil
}

// parseRecord is ParseRecord without the record in the error.
func parseRecord(typ, value string) (r Record, err error) {
	switch typ {
	case "A":
		if r.Addr, err = netip.ParseAddr(value); err != nil || !r.Addr.Is4() {
			err = errors.New("not an IPv4 address")
		}
	case "AAAA":
		if r.Addr, err = netip.ParseAddr(value); err != nil || !r.Addr.Is6() || r.Addr.Is4In6() || r.Addr.Zone() != "" {
			err = errors.New("not an IPv6 address")
		}
	case "TXT":
		r.Text, err = parseText(value)
	case "CNAME":
		r.Host, err = parseHost(value)
	case "MX":
		r.Host, err = parseHost(value, &r.Priority)
	case "SRV":
		r.Host, err = parseHost(value, &r.Priority, &r.Weight, &r.Port)
	default:
		err = errors.New("unknown type")
	}
	return r, err
}

// parseHost returns the host name value ends in and stores the numbers in front
// of it, one for each of numbers.
func parseHost(value string, numbers ...*uint16) (string, error) {
	fields := strings.Fields(value)
	if len(fields) != len(numbers)+1 {
		return "", fmt.Errorf("want %d field(s), got %d", len(numbers)+1, len(fields))
	}
	for i, number := range numbers {
		n, err := strconv.ParseUint(fields[i], 10, 16)
		if err != nil {
			return "", fmt.Errorf("%q is not a number from 0 to 65535", fields[i])
		}
		*number = uint16(n)
	}
	host := strings.ToLower(fields[len(numbers)])
	return host, CheckDNSName(host)
}

// parseText returns what stands between the quotes of a TXT value. It refuses a
// quote or a backslash inside them, which would need Designate's escapes.
func parseText(value string) (string, error) {
	if len(value) < 2 || value[0] != '"' || value[len(value)-1] != '"' {
		return "", errors.New("not one double-quoted string")
	}
	text := value[1 : len(value)-1]
	if len(text) > maxTextLength {
		return "", fmt.Errorf("%d characters exceed the limit of %d", len(text), maxTextLength)
	}
	for _, c := range []byte(text) {
		if c < ' ' || c > '~' || c == '"' || c == '\\' {
			return "", fmt.Errorf("character %q is not allowed", c)
		}
	}
	return text, nil
}

// CheckDNSName reports why name is not a DNS name Designate accepts in the form
// dizzy uses: a trailing dot, at least one label, labels of 1 to 63 lower-case
// letters, digits, hyphens, and underscores that neither start nor end with a
// hyphen, and at most 254 characters with the dot. Designate takes upper case as
// well. dizzy refuses it, so names compare byte for byte.
func CheckDNSName(name string) error {
	labels, ok := strings.CutSuffix(name, ".")
	if !ok {
		return fmt.Errorf("name %q has no trailing dot", name)
	}
	if len(name) > maxNameLength {
		return fmt.Errorf("name %q has %d characters, more than %d", name, len(name), maxNameLength)
	}
	for label := range strings.SplitSeq(labels, ".") {
		if label == "" {
			return fmt.Errorf("name %q has an empty label", name)
		}
		if len(label) > maxLabelLength {
			return fmt.Errorf("label %q of name %q has %d characters, more than %d", label, name, len(label), maxLabelLength)
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return fmt.Errorf("label %q of name %q starts or ends with a hyphen", label, name)
		}
		for _, c := range []byte(label) {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' {
				return fmt.Errorf("label %q of name %q may hold only a-z, 0-9, - and _", label, name)
			}
		}
	}
	return nil
}
