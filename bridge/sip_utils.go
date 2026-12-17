package bridge

import (
	"net"
	"strconv"
	"strings"

	"github.com/emiago/sipgo/sip"
)

func splitHostPort(host string) (string, int) {
	host = strings.TrimSpace(host)
	if host == "" {
		return "", 0
	}
	if h, p, err := net.SplitHostPort(host); err == nil {
		port, err := strconv.Atoi(p)
		if err == nil {
			return h, port
		}
	}
	return host, 0
}

func SIPRegisterRecipient(cfg Config) sip.Uri {
	host, port := splitHostPort(cfg.SIPProvider)
	recipient := sip.Uri{
		User: cfg.SIPAuthUser,
		Host: host,
	}
	if port > 0 {
		recipient.Port = port
	}
	if cfg.SIPTransport != "" {
		recipient.UriParams = sip.HeaderParams{{K: "transport", V: cfg.SIPTransport}}
	}
	return recipient
}

// accountFrom puts the line's account in From. Left empty, sipgo fills in the bridge's own
// host, and hosted PBXs such as onlinepbx answer REGISTER/INVITE with 403 unless the From
// domain is the PBX domain the account lives on. Static peers (no auth_user) keep the default.
func accountFrom(cfg Config) []sip.Header {
	if cfg.SIPAuthUser == "" {
		return nil
	}
	host, _ := splitHostPort(cfg.SIPProvider)
	return []sip.Header{&sip.FromHeader{
		Address: sip.Uri{User: cfg.SIPAuthUser, Host: host},
		Params:  sip.HeaderParams{{K: "tag", V: sip.GenerateTagN(16)}},
	}}
}
