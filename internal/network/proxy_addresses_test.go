package network

import (
	"net"
	"net/netip"
	"testing"

	"git.cluster.aimingupward.com/steve/agent-project-controller/internal/proxy"
)

// The proxy's own address check is the inner wall behind these exclusions: an
// address the network policy keeps out must also be one the proxy refuses to
// dial, so a NetworkPolicy gap never meets a looser proxy.
func TestProxyRefusesNonPublicCIDRs(t *testing.T) {
	for _, raw := range nonPublicCIDRs {
		prefix := netip.MustParsePrefix(raw)
		first := prefix.Masked().Addr()
		last := first
		bytes := last.AsSlice()
		for bit := prefix.Bits(); bit < len(bytes)*8; bit++ {
			bytes[bit/8] |= 0x80 >> (bit % 8)
		}
		last, _ = netip.AddrFromSlice(bytes)
		for _, a := range []netip.Addr{first, first.Next(), last} {
			if proxy.PublicIP(net.IP(a.AsSlice())) {
				t.Errorf("%s: proxy would dial %s", raw, a)
			}
		}
	}
}
