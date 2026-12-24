package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Accounts are not part of this project. A buyer shows a token signed with a shared key, as an
// identity service would issue after it has verified a phone number: "buyer.expiry.signature".

var buyerName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func signToken(key []byte, buyer string, expires time.Time) string {
	payload := buyer + "." + strconv.FormatInt(expires.Unix(), 10)
	return payload + "." + base64.RawURLEncoding.EncodeToString(mac(key, "token:"+payload))
}

func mac(key []byte, text string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(text))
	return m.Sum(nil)
}

func buyerFrom(key []byte, r *http.Request) (string, bool) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	parts := strings.Split(token, ".")
	if !ok || len(parts) != 3 || !buyerName.MatchString(parts[0]) {
		return "", false
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !hmac.Equal(signature, mac(key, "token:"+parts[0]+"."+parts[1])) {
		return "", false
	}
	expires, err := strconv.ParseInt(parts[1], 10, 64)
	return parts[0], err == nil && time.Now().Unix() < expires
}

// network returns a keyed hash of the client's network: a /24 for IPv4 and a /48 for IPv6. Addresses
// themselves are not stored. The header is used only if the operator says that a proxy always sets it,
// because otherwise a bot could send a new address with every request.
func network(key []byte, r *http.Request, header string) string {
	text := r.RemoteAddr
	if header != "" {
		// The last entry was added by our own proxy, the ones before it may be invented.
		values := strings.Split(strings.Join(r.Header.Values(header), ","), ",")
		text = strings.TrimSpace(values[len(values)-1])
	}
	address, err := netip.ParseAddr(text)
	if err != nil {
		port, err := netip.ParseAddrPort(text)
		if err != nil {
			return "unknown" // all in one group, so hiding the address does not help
		}
		address = port.Addr()
	}
	address = address.Unmap().WithZone("")
	bits := 48
	if address.Is4() {
		bits = 24
	}
	prefix, _ := address.Prefix(bits)
	return base64.RawURLEncoding.EncodeToString(mac(key, "network:"+prefix.String())[:12])
}
