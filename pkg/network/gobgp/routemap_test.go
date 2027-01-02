//go:build linux

package gobgp

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	apipb "github.com/osrg/gobgp/v4/api"
	"github.com/osrg/gobgp/v4/pkg/apiutil"
	"github.com/osrg/gobgp/v4/pkg/packet/bgp"
	"github.com/osrg/gobgp/v4/pkg/server"

	"github.com/telekom/BOOTy/pkg/network"
)

var templateMaps = []network.RouteMap{
	{Name: "TAG-FABRIC-IN", Entries: []network.RouteMapEntry{{Seq: 10, SetLocalPreference: new(uint32(90)), SetCommunities: []string{"65169:200"}, SetCommunityAdditive: true}}},
	{Name: "DENY-TAG-FABRIC-OUT", Entries: []network.RouteMapEntry{{Seq: 20}, {Seq: 10, Deny: true, MatchCommunity: "cm-received-fabric"}}},
}

var templateLists = []network.CommunityList{{Name: "cm-received-fabric", Entries: []network.CommunityListEntry{{Communities: []string{"65169:200"}}}}}

// The bm4x template: entries in sequence order, the implicit deny last.
func TestBuildPolicyTemplate(t *testing.T) {
	peers := []policyPeer{{
		name: "fe80::1%eth1", addr: netip.MustParseAddr("fe80::1%eth1"),
		routeMaps: []network.SessionRouteMaps{{Family: "ipv4-unicast", In: "TAG-FABRIC-IN", Out: "DENY-TAG-FABRIC-OUT"}},
	}}
	p, err := buildPolicy(peers, templateMaps, templateLists)
	if err != nil {
		t.Fatal(err)
	}
	im := make([]string, 0, len(p.im))
	ex := make([]string, 0, len(p.ex))
	for _, s := range p.im {
		im = append(im, s.Name+":"+s.GetActions().GetRouteAction().String())
	}
	for _, s := range p.ex {
		ex = append(ex, s.Name+":"+s.GetActions().GetRouteAction().String())
	}
	wantIm := "rm-in-TAG-FABRIC-IN-ipv4-unicast-10:ROUTE_ACTION_ACCEPT rm-in-TAG-FABRIC-IN-ipv4-unicast-deny:ROUTE_ACTION_REJECT"
	wantEx := "rm-out-DENY-TAG-FABRIC-OUT-ipv4-unicast-10-0:ROUTE_ACTION_REJECT rm-out-DENY-TAG-FABRIC-OUT-ipv4-unicast-20:ROUTE_ACTION_ACCEPT rm-out-DENY-TAG-FABRIC-OUT-ipv4-unicast-deny:ROUTE_ACTION_REJECT"
	if strings.Join(im, " ") != wantIm || strings.Join(ex, " ") != wantEx {
		t.Fatalf("import %v\nexport %v", im, ex)
	}
	tag := p.im[0].GetActions()
	if tag.GetLocalPref().GetValue() != 90 || tag.GetCommunity().GetType() != apipb.CommunityAction_TYPE_ADD || tag.GetCommunity().GetCommunities()[0] != "65169:200" {
		t.Fatalf("TAG-FABRIC-IN actions = %v", tag)
	}
	for _, set := range p.sets {
		if set.GetDefinedType() == apipb.DefinedType_DEFINED_TYPE_NEIGHBOR && set.GetList()[0] != "fe80::1%eth1/128" {
			t.Fatalf("neighbor set %s = %v, want the address with its zone", set.GetName(), set.GetList())
		}
	}
	if _, err := buildPolicy(peers, templateMaps[:1], nil); err == nil {
		t.Fatal("undefined route-map accepted")
	}
	deny := []network.CommunityList{{Name: "cm-received-fabric", Entries: []network.CommunityListEntry{{Deny: true, Communities: []string{"1:1"}}}}}
	if _, err := buildPolicy(peers, templateMaps, deny); err == nil {
		t.Fatal("community-list deny entry accepted")
	}
}

// Only a link-local address keeps its zone: GoBGP sees a zone only on a
// link-local neighbor (the TCP scope), so a zone on another address would
// never match.
func TestHostPrefix(t *testing.T) {
	for in, want := range map[string]string{
		"fe80::1%eth0":     "fe80::1%eth0/128",
		"fe80::1":          "fe80::1/128",
		"2001:db8::1%eth0": "2001:db8::1/128",
		"2001:db8::1":      "2001:db8::1/128",
		"192.0.2.1":        "192.0.2.1/32",
	} {
		if got := hostPrefix(netip.MustParseAddr(in)); got != want {
			t.Errorf("hostPrefix(%s) = %s, want %s", in, got, want)
		}
	}
}

// Two GoBGP servers: the fabric (AS 65500) sends three routes to BOOTy's
// server (AS 4210000017; the session has local-as 65501 and allowas-in 3)
// with the template import route-map. Mirrors FRR bgp_route_map topo2
// (local preference and additive community) and bgp_as_allow_in (local-as
// loop with allowas-in).
func TestPolicyInGoBGP(t *testing.T) {
	ctx := context.Background()
	port := freePort(t)
	fabric := startServer(t, 65500, "10.0.0.1", port)
	booty := startServer(t, 4210000017, "192.0.2.17", -1)
	addr := "127.0.0.1"
	// BOOTy peers with local-as 65501 like in production. The fabric
	// paths carry the router AS of BOOTy. GoBGP counts it against
	// allow-own-as like FRR (bgp_route.c, aspath_loop_check on bgp->as).
	if err := fabric.AddPeer(ctx, &apipb.AddPeerRequest{Peer: &apipb.Peer{
		Conf:      &apipb.PeerConf{NeighborAddress: addr, PeerAsn: 65501},
		Transport: &apipb.Transport{PassiveMode: true},
		AfiSafis:  ipv4Families(),
	}}); err != nil {
		t.Fatal(err)
	}
	// A second fabric peer (AS 65502) with only the export route-map.
	port2 := freePort(t)
	other := startServerAt(t, 65502, "10.0.0.2", "127.0.0.2", port2)
	if err := other.AddPeer(ctx, &apipb.AddPeerRequest{Peer: &apipb.Peer{
		Conf:      &apipb.PeerConf{NeighborAddress: addr, PeerAsn: 4210000017},
		Transport: &apipb.Transport{PassiveMode: true},
		AfiSafis:  ipv4Families(),
	}}); err != nil {
		t.Fatal(err)
	}
	u := &UnderlayTier{bgp: booty, log: slog.Default(), cfg: &Config{
		RouteMaps: templateMaps, CommunityLists: templateLists, ASN: 4210000017,
		Sessions: []network.BGPSession{
			{Name: addr, RemoteASN: 65500, LocalASN: 65501, AllowASIn: 3,
				RouteMaps: []network.SessionRouteMaps{{Family: "ipv4-unicast", In: "TAG-FABRIC-IN", Out: "DENY-TAG-FABRIC-OUT"}}},
			{Name: "127.0.0.2", RemoteASN: 65502,
				RouteMaps: []network.SessionRouteMaps{{Family: "ipv4-unicast", Out: "DENY-TAG-FABRIC-OUT"}}},
		},
	}}
	for _, peer := range []struct {
		addr    string
		asn     uint32
		port    int
		localAS uint32
	}{{addr, 65500, port, 65501}, {"127.0.0.2", 65502, port2, 0}} {
		if err := booty.AddPeer(ctx, &apipb.AddPeerRequest{Peer: &apipb.Peer{
			Conf:      &apipb.PeerConf{NeighborAddress: peer.addr, PeerAsn: peer.asn, LocalAsn: peer.localAS, AllowOwnAsn: 3},
			Transport: &apipb.Transport{RemotePort: uint32(peer.port)}, //nolint:gosec // test port
			AfiSafis:  ipv4Families(),
			Timers:    &apipb.Timers{Config: &apipb.TimersConfig{ConnectRetry: 1}},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := u.installPolicies(ctx); err != nil {
		t.Fatal(err)
	}
	for prefix, prepend := range map[string]int{"203.0.113.0/24": 4, "203.0.113.128/25": 3, "198.51.100.0/24": 0} {
		addRoute(t, fabric, prefix, prepend)
	}
	addRoute(t, booty, "192.0.2.17/32", 0)
	got := map[string]*apipb.Path{}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) && len(got) < 3 {
		clear(got)
		for prefix, paths := range listPaths(t, booty, ipv4Families()[0].GetConfig().GetFamily()) {
			got[prefix] = paths[0]
		}
		time.Sleep(200 * time.Millisecond)
	}
	if _, ok := got["203.0.113.0/24"]; ok {
		t.Error("path with the router AS 4 times imported, want rejected (allowas-in 3)")
	}
	for _, prefix := range []string{"203.0.113.128/25", "198.51.100.0/24"} {
		p, ok := got[prefix]
		if !ok {
			t.Fatalf("%s not imported; have %v", prefix, got)
		}
		lp, comms := pathPolicyAttrs(t, p)
		if lp != 90 || len(comms) != 1 || comms[0] != 65169<<16|200 {
			t.Errorf("%s: local-pref %d communities %v, want 90 and 65169:200", prefix, lp, comms)
		}
	}
	// DENY-TAG-FABRIC-OUT: the tagged fabric routes do not reach the other
	// peer, the own route does.
	var sent []string
	for time.Now().Before(deadline) {
		sent = sent[:0]
		sent = slices.AppendSeq(sent, maps.Keys(listPaths(t, other, ipv4Families()[0].GetConfig().GetFamily())))
		if len(sent) > 0 {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	time.Sleep(time.Second) // let more updates arrive, if any were sent
	sent = sent[:0]
	sent = slices.AppendSeq(sent, maps.Keys(listPaths(t, other, ipv4Families()[0].GetConfig().GetFamily())))
	if len(sent) != 1 || sent[0] != "192.0.2.17/32" {
		t.Errorf("other peer received %v, want only 192.0.2.17/32", sent)
	}
}

// GoBGP rejects a path that carries the router AS more often than
// allowas-in permits on a session with local-as 65501, in every address
// family, for eBGP and for iBGP (remote-as equal to the local-as). FRR:
// bgp_route.c, aspath_loop_check on bgp->as.
func TestRouterASLoopCheck(t *testing.T) {
	const routerAS, localAS = 4210000017, 65501
	families := []string{"ipv4-unicast", "ipv6-unicast", "l2vpn-evpn"}
	for name, tt := range map[string]struct {
		remoteAS uint32
		allow    int
		want     []int // occurrences of the router AS in the accepted paths
	}{
		"eBGP allowas-in 3":  {65500, 3, []int{0, 3}},
		"eBGP no allowas-in": {65500, 0, []int{0}},
		"iBGP allowas-in 3":  {localAS, 3, []int{0, 3}},
		"iBGP no allowas-in": {localAS, 0, []int{0}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			port := freePort(t)
			fabric := startServer(t, tt.remoteAS, "10.0.0.1", port)
			booty := startServer(t, routerAS, "192.0.2.17", -1)
			s := &network.BGPSession{
				RemoteASN: tt.remoteAS, LocalASN: localAS, Internal: tt.remoteAS == localAS, AllowASIn: tt.allow,
				IPv4Unicast: true, IPv6Unicast: true, L2VPNEVPN: true, ConnectRetry: 1, KeepaliveTime: 3, HoldTime: 9,
			}
			if err := fabric.AddPeer(ctx, &apipb.AddPeerRequest{Peer: &apipb.Peer{
				Conf:      &apipb.PeerConf{NeighborAddress: "127.0.0.1", PeerAsn: localAS},
				Transport: &apipb.Transport{PassiveMode: true},
				AfiSafis:  sessionFamilies(s),
			}}); err != nil {
				t.Fatal(err)
			}
			for i, n := range []int{4, 3, 0} { // the rejected path first
				for _, family := range families {
					addLoopRoute(t, fabric, family, i, n, routerAS)
				}
			}
			peer := buildSessionPeer(&Config{ASN: routerAS}, s, "127.0.0.1")
			peer.Transport.RemotePort = uint32(port) //nolint:gosec // test port
			if err := booty.AddPeer(ctx, &apipb.AddPeerRequest{Peer: peer}); err != nil {
				t.Fatal(err)
			}
			got := func() map[string][]int {
				out := map[string][]int{}
				for i, af := range sessionFamilies(s) {
					for _, paths := range listPaths(t, booty, af.GetConfig().GetFamily()) {
						out[families[i]] = append(out[families[i]], asCount(paths[0], routerAS))
					}
					slices.Sort(out[families[i]])
				}
				return out
			}
			want := map[string][]int{}
			for _, family := range families {
				want[family] = tt.want
			}
			// The Adj-RIB-In also counts the rejected paths as received, so
			// with three received paths per family no update is missing.
			done := func() bool {
				n := 0
				if err := booty.ListPeer(ctx, &apipb.ListPeerRequest{}, func(p *apipb.Peer) {
					for _, af := range p.GetAfiSafis() {
						if st := af.GetState(); st.GetReceived() == 3 && st.GetAccepted() == uint64(len(tt.want)) {
							n++
						}
					}
				}); err != nil {
					t.Fatal(err)
				}
				return n == len(families) && reflect.DeepEqual(got(), want)
			}
			tick := time.NewTicker(100 * time.Millisecond)
			defer tick.Stop()
			timeout := time.After(30 * time.Second)
			for !done() {
				select {
				case <-tick.C:
				case <-timeout:
					t.Fatalf("accepted paths by occurrences of the router AS = %v, want %v, of 3 received paths per family", got(), want)
				}
			}
		})
	}
}

// addLoopRoute adds route i of a family with n times as in its AS path.
func addLoopRoute(t *testing.T, s *server.BgpServer, family string, i, n int, as uint32) {
	t.Helper()
	var (
		fam     *apipb.Family
		nlri    *apipb.NLRI
		nextHop = "192.0.2.1"
		err     error
	)
	switch family {
	case "ipv4-unicast":
		fam = &apipb.Family{Afi: apipb.Family_AFI_IP, Safi: apipb.Family_SAFI_UNICAST}
		nlri = &apipb.NLRI{Nlri: &apipb.NLRI_Prefix{Prefix: &apipb.IPAddressPrefix{Prefix: fmt.Sprintf("203.0.113.%d", i), PrefixLen: 32}}}
	case "ipv6-unicast":
		nextHop = "2001:db8::1"
		fam = &apipb.Family{Afi: apipb.Family_AFI_IP6, Safi: apipb.Family_SAFI_UNICAST}
		nlri = &apipb.NLRI{Nlri: &apipb.NLRI_Prefix{Prefix: &apipb.IPAddressPrefix{Prefix: fmt.Sprintf("2001:db8:1::%d", i), PrefixLen: 128}}}
	default:
		fam = &apipb.Family{Afi: apipb.Family_AFI_L2VPN, Safi: apipb.Family_SAFI_EVPN}
		if nlri, err = buildEVPNType5NLRI(mustRD(t, "65169:3000"), fmt.Sprintf("203.0.113.%d/32", i), "0.0.0.0", 3000); err != nil {
			t.Fatal(err)
		}
	}
	attrs := []*apipb.Attribute{originIGP(), {Attr: &apipb.Attribute_MpReach{MpReach: &apipb.MpReachNLRIAttribute{
		Family: fam, NextHops: []string{nextHop}, Nlris: []*apipb.NLRI{nlri},
	}}}}
	if n > 0 {
		attrs = append(attrs, &apipb.Attribute{Attr: &apipb.Attribute_AsPath{AsPath: &apipb.AsPathAttribute{
			Segments: []*apipb.AsSegment{{Type: apipb.AsSegment_TYPE_AS_SEQUENCE, Numbers: slices.Repeat([]uint32{as}, n)}},
		}}})
	}
	if err := addPath(s, &apipb.Path{Family: fam, Nlri: nlri, Pattrs: attrs}); err != nil {
		t.Fatal(err)
	}
}

// asCount is how often as is in the AS path of p.
func asCount(p *apipb.Path, as uint32) int {
	n := 0
	for _, a := range p.GetPattrs() {
		for _, seg := range a.GetAsPath().GetSegments() {
			for _, v := range seg.GetNumbers() {
				if v == as {
					n++
				}
			}
		}
	}
	return n
}

func startServerAt(t *testing.T, asn uint32, id, listen string, port int) *server.BgpServer {
	t.Helper()
	s := server.NewBgpServer()
	go s.Serve()
	t.Cleanup(s.Stop)
	if err := s.StartBgp(context.Background(), &apipb.StartBgpRequest{Global: &apipb.Global{
		Asn: asn, RouterId: id, ListenPort: int32(port), ListenAddresses: []string{listen}, //nolint:gosec // test port
	}}); err != nil {
		t.Fatal(err)
	}
	return s
}

func freePort(t *testing.T) int {
	t.Helper()
	var lc net.ListenConfig
	l, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close() //nolint:errcheck // test
	return l.Addr().(*net.TCPAddr).Port
}

func startServer(t *testing.T, asn uint32, id string, port int) *server.BgpServer {
	t.Helper()
	s := server.NewBgpServer()
	go s.Serve()
	t.Cleanup(s.Stop)
	g := &apipb.Global{Asn: asn, RouterId: id, ListenPort: int32(port)} //nolint:gosec // test port
	if port > 0 {
		g.ListenAddresses = []string{"127.0.0.1"}
	}
	if err := s.StartBgp(context.Background(), &apipb.StartBgpRequest{Global: g}); err != nil {
		t.Fatal(err)
	}
	return s
}

func addRoute(t *testing.T, s *server.BgpServer, prefix string, prepend int) {
	t.Helper()
	pfx := netip.MustParsePrefix(prefix)
	nlri := &apipb.NLRI{Nlri: &apipb.NLRI_Prefix{Prefix: &apipb.IPAddressPrefix{Prefix: pfx.Addr().String(), PrefixLen: uint32(pfx.Bits())}}} //nolint:gosec // test
	attrs := []*apipb.Attribute{
		{Attr: &apipb.Attribute_Origin{Origin: &apipb.OriginAttribute{Origin: 0}}},
		{Attr: &apipb.Attribute_NextHop{NextHop: &apipb.NextHopAttribute{NextHop: "10.0.0.1"}}},
	}
	if prepend > 0 {
		asns := make([]uint32, prepend)
		for i := range asns {
			asns[i] = 4210000017 // the router AS of the BOOTy servers
		}
		attrs = append(attrs, &apipb.Attribute{Attr: &apipb.Attribute_AsPath{AsPath: &apipb.AsPathAttribute{
			Segments: []*apipb.AsSegment{{Type: apipb.AsSegment_TYPE_AS_SEQUENCE, Numbers: asns}},
		}}})
	}
	if err := addPath(s, &apipb.Path{
		Family: &apipb.Family{Afi: apipb.Family_AFI_IP, Safi: apipb.Family_SAFI_UNICAST}, Nlri: nlri, Pattrs: attrs,
	}); err != nil {
		t.Fatalf("add %s: %v", prefix, err)
	}
}

func pathPolicyAttrs(t *testing.T, p *apipb.Path) (lp uint32, comms []uint32) {
	t.Helper()
	for _, a := range p.GetPattrs() {
		if v := a.GetLocalPref(); v != nil {
			lp = v.GetLocalPref()
		}
		if v := a.GetCommunities(); v != nil {
			comms = v.GetCommunities()
		}
	}
	return lp, comms
}

// listPaths returns the paths of the global RIB of a family by prefix, as
// the API types (GoBGP v4 ListPath returns native types).
func listPaths(t *testing.T, s *server.BgpServer, family *apipb.Family) map[string][]*apipb.Path {
	t.Helper()
	out := map[string][]*apipb.Path{}
	err := s.ListPath(apiutil.ListPathRequest{TableType: apipb.TableType_TABLE_TYPE_GLOBAL, Family: apiutil.ToFamily(family)},
		func(prefix bgp.NLRI, paths []*apiutil.Path) {
			for _, p := range paths {
				ap, err := apiPath(p)
				if err != nil {
					t.Error(err)
					continue
				}
				out[prefix.String()] = append(out[prefix.String()], ap)
			}
		})
	if err != nil {
		t.Fatalf("list paths: %v", err)
	}
	return out
}

// Mirrors FRR evpn_type5_test_topo1 test_RT_verification_manual: with
// explicit import route targets any of them imports a route, other route
// targets do not; exports carry every export route target.
func TestExplicitRouteTargets(t *testing.T) {
	o := &OverlayTier{cfg: &Config{ASN: 4210000017, ProvisionVNI: 3000, ImportRTs: []string{"65169:3000", "65169:3001"}, ExportRTs: []string{"65169:3000", "4210000017:7"}}}
	path := func(rts ...[2]uint32) *apipb.Path {
		comms := make([]*apipb.ExtendedCommunity, 0, len(rts))
		for _, rt := range rts {
			a, err := buildRouteTarget(rt[0], rt[1])
			if err != nil {
				t.Fatal(err)
			}
			comms = append(comms, a)
		}
		return &apipb.Path{Pattrs: []*apipb.Attribute{extCommunities(comms...)}}
	}
	for name, tc := range map[string]struct {
		p    *apipb.Path
		want bool
	}{
		"second import RT": {path([2]uint32{65169, 3001}), true},
		"other RT":         {path([2]uint32{65169, 9}), false},
		"auto RT":          {path([2]uint32{4210000017, 3000}), false},
		"no RT":            {path(), false},
	} {
		if got, err := o.importsRoute(tc.p); err != nil || got != tc.want {
			t.Errorf("%s: imports %v (%v), want %v", name, got, err, tc.want)
		}
	}
	nlri, err := buildEVPNType5NLRI(mustRD(t, "4210000017:3000"), "2001:db8::/64", "::", 3000)
	if err != nil {
		t.Fatal(err)
	}
	attrs, err := buildType5PathAttrsRTs(nlri, "192.0.2.17", 4210000017, 3000, o.exportRTSpecs(), "")
	if err != nil {
		t.Fatal(err)
	}
	p := &apipb.Path{Pattrs: attrs}
	for _, rt := range [][2]uint32{{65169, 3000}, {4210000017, 7}} {
		if !matchesLocalRT(p, rt[0], rt[1]) {
			t.Errorf("export misses RT %d:%d", rt[0], rt[1])
		}
	}
}

// "bgp ebgp-requires-policy": an eBGP peer without a route-map in a family
// and direction gets reject statements there; iBGP peers and peers with
// the rule off get none.
func TestBuildPolicyEBGPRequiresPolicy(t *testing.T) {
	peers := []policyPeer{
		{name: "192.0.2.1", addr: netip.MustParseAddr("192.0.2.1"), requirePolicy: true, families: []string{"ipv4-unicast", "l2vpn-evpn"},
			routeMaps: []network.SessionRouteMaps{{Family: "ipv4-unicast", In: "TAG-FABRIC-IN"}}},
		{name: "192.0.2.2", addr: netip.MustParseAddr("192.0.2.2"), families: []string{"ipv4-unicast"}},
	}
	p, err := buildPolicy(peers, templateMaps, templateLists)
	if err != nil {
		t.Fatal(err)
	}
	want := []policyReject{{"192.0.2.1", "out", "ipv4-unicast"}, {"192.0.2.1", "in", "l2vpn-evpn"}, {"192.0.2.1", "out", "l2vpn-evpn"}}
	if len(p.rejected) != len(want) {
		t.Fatalf("rejected = %v, want %v", p.rejected, want)
	}
	for i := range want {
		if p.rejected[i] != want[i] {
			t.Errorf("rejected[%d] = %v, want %v", i, p.rejected[i], want[i])
		}
	}
	var names []string
	for _, st := range append(append([]*apipb.Statement{}, p.im...), p.ex...) {
		if strings.HasPrefix(st.GetName(), "ebgp-requires-policy") {
			names = append(names, st.GetName())
			if st.GetActions().GetRouteAction() != apipb.RouteAction_ROUTE_ACTION_REJECT {
				t.Errorf("%s does not reject", st.GetName())
			}
		}
	}
	if got := strings.Join(names, " "); got != "ebgp-requires-policy-in-l2vpn-evpn ebgp-requires-policy-out-ipv4-unicast ebgp-requires-policy-out-l2vpn-evpn" {
		t.Errorf("statements = %s", got)
	}
}

// In GoBGP: with the rule on and no route-map, the eBGP peer exchanges no
// routes, like FRR; with it off, both routes go through.
func TestEBGPRequiresPolicyInGoBGP(t *testing.T) {
	for _, required := range []bool{true, false} {
		t.Run(map[bool]string{true: "on", false: "off"}[required], func(t *testing.T) {
			ctx := context.Background()
			port := freePort(t)
			fabric := startServer(t, 65500, "10.0.0.1", port)
			booty := startServer(t, 4210000017, "192.0.2.17", -1)
			addr := "127.0.0.1"
			if err := fabric.AddPeer(ctx, &apipb.AddPeerRequest{Peer: &apipb.Peer{
				Conf:      &apipb.PeerConf{NeighborAddress: addr, PeerAsn: 4210000017},
				Transport: &apipb.Transport{PassiveMode: true},
				AfiSafis:  ipv4Families(),
			}}); err != nil {
				t.Fatal(err)
			}
			if err := booty.AddPeer(ctx, &apipb.AddPeerRequest{Peer: &apipb.Peer{
				Conf:      &apipb.PeerConf{NeighborAddress: addr, PeerAsn: 65500},
				Transport: &apipb.Transport{RemotePort: uint32(port)}, //nolint:gosec // test port
				AfiSafis:  ipv4Families(),
				Timers:    &apipb.Timers{Config: &apipb.TimersConfig{ConnectRetry: 1}},
			}}); err != nil {
				t.Fatal(err)
			}
			u := &UnderlayTier{bgp: booty, log: slog.Default(), cfg: &Config{Sessions: []network.BGPSession{
				{Name: addr, RemoteASN: 65500, IPv4Unicast: true, EBGPRequiresPolicy: required},
			}}}
			if err := u.installPolicies(ctx); err != nil {
				t.Fatal(err)
			}
			addRoute(t, fabric, "198.51.100.0/24", 0)
			addRoute(t, booty, "192.0.2.17/32", 0)
			count := func(s *server.BgpServer) int {
				return len(listPaths(t, s, ipv4Families()[0].GetConfig().GetFamily()))
			}
			established := func() bool {
				up := false
				_ = booty.ListPeer(ctx, &apipb.ListPeerRequest{Address: addr}, func(p *apipb.Peer) {
					up = p.GetState().GetSessionState() == apipb.PeerState_SESSION_STATE_ESTABLISHED
				})
				return up
			}
			deadline := time.Now().Add(30 * time.Second)
			for time.Now().Before(deadline) && !established() {
				time.Sleep(200 * time.Millisecond)
			}
			if !established() {
				t.Fatal("session not established")
			}
			// Updates follow within a second; wait longer before counting.
			for end := time.Now().Add(5 * time.Second); time.Now().Before(end) && (count(booty) != 2 || count(fabric) != 2); {
				time.Sleep(200 * time.Millisecond)
			}
			want := map[bool]int{true: 1, false: 2}[required]
			if b, f := count(booty), count(fabric); b != want || f != want {
				t.Errorf("routes: booty %d, fabric %d, want %d each", b, f, want)
			}
		})
	}
}

// Every statement of a route-map and of "bgp ebgp-requires-policy" matches
// only its own family: l2vpn-evpn and ipv6-unicast as well as ipv4-unicast.
func TestBuildPolicyFamilies(t *testing.T) {
	want := map[string][2]string{
		"ipv4-unicast": {"AFI_IP", "SAFI_UNICAST"},
		"ipv6-unicast": {"AFI_IP6", "SAFI_UNICAST"},
		"l2vpn-evpn":   {"AFI_L2VPN", "SAFI_EVPN"},
	}
	peers := []policyPeer{{
		name: "192.0.2.1", addr: netip.MustParseAddr("192.0.2.1"), requirePolicy: true,
		families: []string{"ipv4-unicast", "ipv6-unicast", "l2vpn-evpn"},
		routeMaps: []network.SessionRouteMaps{
			{Family: "l2vpn-evpn", In: "TAG-FABRIC-IN", Out: "DENY-TAG-FABRIC-OUT"},
			{Family: "ipv6-unicast", In: "TAG-FABRIC-IN"},
		},
	}}
	p, err := buildPolicy(peers, templateMaps, templateLists)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, st := range append(append([]*apipb.Statement{}, p.im...), p.ex...) {
		var fam string
		for f := range want {
			if strings.Contains(st.GetName(), "-"+f) {
				fam = f
			}
		}
		if fam == "" {
			t.Fatalf("statement %s names no family", st.GetName())
		}
		got := st.GetConditions().GetAfiSafiIn()
		if len(got) != 1 || got[0].GetAfi().String() != want[fam][0] || got[0].GetSafi().String() != want[fam][1] {
			t.Errorf("%s: AfiSafiIn %v, want %v", st.GetName(), got, want[fam])
		}
		seen[fam]++
	}
	// evpn: in and out maps; ipv6: in map and a requires-policy reject out;
	// ipv4: requires-policy rejects in and out.
	if seen["l2vpn-evpn"] == 0 || seen["ipv6-unicast"] == 0 || seen["ipv4-unicast"] != 2 {
		t.Fatalf("statements per family = %v", seen)
	}
}

// A community-list entry with two communities matches only a route with
// both (FRR: all communities of the entry), so the condition is ALL.
func TestBuildPolicyCommunityListAll(t *testing.T) {
	lists := []network.CommunityList{{Name: "cm-received-fabric", Entries: []network.CommunityListEntry{{Communities: []string{"65169:200", "65169:201"}}}}}
	peers := []policyPeer{{name: "192.0.2.1", addr: netip.MustParseAddr("192.0.2.1"),
		routeMaps: []network.SessionRouteMaps{{Family: "ipv4-unicast", Out: "DENY-TAG-FABRIC-OUT"}}}}
	p, err := buildPolicy(peers, templateMaps, lists)
	if err != nil {
		t.Fatal(err)
	}
	cond := p.ex[0].GetConditions().GetCommunitySet()
	if cond.GetType() != apipb.MatchSet_TYPE_ALL {
		t.Fatalf("community condition %v, want ALL", cond)
	}
	for _, set := range p.sets {
		if set.GetName() == cond.GetName() && strings.Join(set.GetList(), " ") != "65169:200 65169:201" {
			t.Fatalf("community set %v, want both communities", set.GetList())
		}
	}
}

// The BGP_PEER_MODE peers: BGP_ROUTE_MAP_IN/OUT in every family,
// BGP_LOCAL_AS and BGP_ALLOWAS_IN on the unnumbered peers, and
// BGP_EBGP_REQUIRES_POLICY on the unnumbered peers (always eBGP) and on
// numbered eBGP peers, not on numbered iBGP peers.
func TestPolicyPeersNative(t *testing.T) {
	maps := []network.SessionRouteMaps{
		{Family: "ipv4-unicast", In: "TAG-FABRIC-IN", Out: "DENY-TAG-FABRIC-OUT"},
		{Family: "ipv6-unicast", In: "TAG-FABRIC-IN", Out: "DENY-TAG-FABRIC-OUT"},
		{Family: "l2vpn-evpn", In: "TAG-FABRIC-IN", Out: "DENY-TAG-FABRIC-OUT"},
	}
	all := []string{"ipv4-unicast", "ipv6-unicast", "l2vpn-evpn"}
	for _, tt := range []struct {
		name      string
		remoteASN uint32
		numbered  bool // requirePolicy of the numbered peer
	}{{"eBGP", 65100, true}, {"iBGP", 0, false}} {
		t.Run(tt.name, func(t *testing.T) {
			u := &UnderlayTier{
				cfg: &Config{ASN: 65000, RemoteASN: tt.remoteASN, RouteMapIn: "TAG-FABRIC-IN", RouteMapOut: "DENY-TAG-FABRIC-OUT",
					LocalAS: 65501, AllowASIn: 3, EBGPRequiresPolicy: true, NeighborAddrs: []string{"198.51.100.1"}},
				ifacePeers: map[string]string{"eth1": "fe80::1%eth1"},
			}
			want := []policyPeer{
				{name: "fe80::1%eth1", addr: netip.MustParseAddr("fe80::1%eth1"), routeMaps: maps, requirePolicy: true, families: all},
				{name: "198.51.100.1", addr: netip.MustParseAddr("198.51.100.1"), routeMaps: maps, requirePolicy: tt.numbered, families: all},
			}
			if got := u.policyPeers(); !reflect.DeepEqual(got, want) {
				t.Fatalf("policyPeers =\n%+v\nwant\n%+v", got, want)
			}
		})
	}
	// Without BGP_ROUTE_MAP_IN/OUT the peers have no route-maps.
	u := &UnderlayTier{cfg: &Config{ASN: 65000}, ifacePeers: map[string]string{"eth1": "fe80::1%eth1"}}
	if got := u.policyPeers(); len(got) != 1 || got[0].routeMaps != nil || got[0].requirePolicy {
		t.Fatalf("policyPeers without options = %+v", got)
	}
}

// An frr.conf iBGP session never gets "bgp ebgp-requires-policy", even with
// the rule on and no route-maps; the same session as eBGP does.
func TestPolicyPeersSessionsRequirePolicy(t *testing.T) {
	for _, tt := range []struct {
		name     string
		internal bool
		asn      uint32
		want     bool
	}{{"iBGP", true, 0, false}, {"eBGP", false, 65500, true}} {
		u := &UnderlayTier{cfg: &Config{ASN: 65000, Sessions: []network.BGPSession{
			{Name: "10.10.10.1", Internal: tt.internal, RemoteASN: tt.asn, EBGPRequiresPolicy: true, L2VPNEVPN: true},
		}}}
		peers := u.policyPeers()
		if len(peers) != 1 || peers[0].requirePolicy != tt.want {
			t.Errorf("%s: policyPeers = %+v, want requirePolicy %v", tt.name, peers, tt.want)
		}
	}
}
