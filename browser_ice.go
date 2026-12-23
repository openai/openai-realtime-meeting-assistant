package main

import (
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// The demo has no authentication. Only publish credential-free STUN URLs.
type browserICEServer struct {
	URLs []string `json:"urls"`
}

func browserSTUNURLs(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	urls := strings.Split(raw, ",")
	for i, entry := range urls {
		urls[i] = strings.TrimSpace(entry)
		if !validSTUNURL(urls[i]) {
			// A misconfigured entry could contain credentials.
			return nil, fmt.Errorf("BROWSER_STUN_URLS entry %d must be stun:host[:port]", i+1)
		}
	}
	return urls, nil
}

var hostLabel = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

func validSTUNURL(raw string) bool {
	address, ok := strings.CutPrefix(raw, "stun:")
	if !ok || address == "" || strings.HasSuffix(address, ":") {
		return false
	}
	// Parse the STUN authority without allowing userinfo, paths, queries or fragments.
	u, err := url.Parse("stun://" + address)
	if err != nil || u.Host != address {
		return false
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return false
		}
	}
	host := u.Hostname()
	if strings.HasPrefix(address, "[") {
		ip, err := netip.ParseAddr(host)
		return err == nil && ip.Is6()
	}
	if strings.Trim(host, "0123456789.") == "" {
		ip, err := netip.ParseAddr(host)
		return err == nil && ip.Is4()
	}
	if len(host) > 253 {
		return false
	}
	for label := range strings.SplitSeq(strings.TrimSuffix(host, "."), ".") {
		if !hostLabel.MatchString(label) {
			return false
		}
	}
	return true
}
