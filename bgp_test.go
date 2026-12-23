package main

import (
	"strings"
	"testing"
)

const sampleBGPRouterCell = `<span style='color:#009000;'>
<div style='margin-bottom:10px'>
Route 8.8.8.0/24 announced by <a target='_blank' href='https://records.ping.pe/AS15169'>AS15169</a>
 GOOGLE - LLC [ARIN]
</div>
<div style='margin-bottom:10px; line-height:14px;'>
<div style='margin-bottom:3px;'>AS path:</div>
<div style='display:flex; flex-wrap:wrap; gap:8px 12px; align-items:flex-start;'>
<div style='min-width:0;'>
<div><a target='_blank' href='https://records.ping.pe/AS1299'>1299</a></div>
<div style='overflow-wrap:anywhere;'>TWELVE99</div>
</div>
<div style='min-width:0;'>
<div><a target='_blank' href='https://records.ping.pe/AS15169'>15169</a></div>
<div style='overflow-wrap:anywhere;'>GOOGLE - LLC</div>
</div>
</div>
</div>
<div style='line-height:14px;'>
<div style='margin-bottom:3px;'>Communities:</div>
<div style='max-width:100%; overflow-wrap:anywhere; word-break:break-word;'>
1299:4000 1299:25000 1299:55000
</div>
</div>
</span>`

func TestParsePingPeBGPResultCell(t *testing.T) {
	prefix, asn, name, registry, path, communities, ok := parsePingPeBGPResultCell(sampleBGPRouterCell)
	if !ok {
		t.Fatal("expected ok")
	}
	if prefix != "8.8.8.0/24" || asn != "AS15169" || name != "GOOGLE - LLC" || registry != "ARIN" {
		t.Fatalf("header: %q %q %q %q", prefix, asn, name, registry)
	}
	if len(path) != 2 || path[0].ASN != "AS1299" || path[0].Name != "TWELVE99" || path[1].ASN != "AS15169" {
		t.Fatalf("path: %+v", path)
	}
	if len(communities) != 3 || communities[0] != "1299:4000" {
		t.Fatalf("communities: %v", communities)
	}

	if _, _, _, _, _, _, ok := parsePingPeBGPResultCell(`<span style='color:#808080'>Network not found</span>`); ok {
		t.Fatal("expected failure for network not found")
	}
	_, _, _, _, _, communities, ok = parsePingPeBGPResultCell(`<span style='color:#009000;'><div>Route 1.1.1.0/24 announced by <a href='#'>AS13335</a> CLOUDFLARENET [ARIN]</div><div><div>Communities:</div><div>none</div></div></span>`)
	if !ok || len(communities) != 0 {
		t.Fatalf("none communities should be empty: %v", communities)
	}
}

func TestParsePingPeBGPRouterMeta(t *testing.T) {
	page := []byte(`<tr id='bgp-US_CA_999-tr'>
<td id='bgp-US_CA_999-location'>
    <a target='_blank' style='color:rgb(240, 240, 240);' href='https://bgp-lg.ping.pe/US_CA_999/8.8.8.0/24'>USA, CA, Los Angeles</a>
</td>
<td id='bgp-US_CA_999-provider'>
    AS1299 Arelion
</td>
</tr>`)
	meta := parsePingPeBGPRouterMeta(page, "US_CA_999")
	if meta.Location != "USA, CA, Los Angeles" || meta.Provider != "AS1299 Arelion" {
		t.Fatalf("%+v", meta)
	}
}

func TestPingPeBGPLoadPageParsing(t *testing.T) {
	page := `<script>
const bgpRouters = ["US_CA_999","JP_20"];
const bgpLookupTarget = "8.8.8.0\/24";
const tokens = {"US_CA_999":{"token":"abc","timestamp":1798001748},"JP_20":{"token":"def","timestamp":1798001749}};
const ripeBgpLookupTarget = "8.8.8.0\/24";
const ripeBgpLookupToken = "ripertoken";
const url = `/ajax_getRipeBgpLookupResult.php?query=${encodeURIComponent(ripeBgpLookupTarget)}&token=${ripeBgpLookupToken}&timestamp=1798001748&show_all=`;
</script>
<tr id='bgp-US_CA_999-tr'><td id='bgp-US_CA_999-location'><a href='#'>USA, CA, Los Angeles</a></td><td id='bgp-US_CA_999-provider'>AS1299 Arelion</td></tr>
<tr id='bgp-JP_20-tr'><td id='bgp-JP_20-location'><a href='#'>Japan, Tokyo</a></td><td id='bgp-JP_20-provider'>AS2914 NTT</td></tr>`
	if !pingPeBGPRoutersRe.MatchString(page) || !pingPeBGPTokensRe.MatchString(page) || !pingPeBGPRouterTgtRe.MatchString(page) {
		t.Fatal("page regexes did not match")
	}
	if got := pingPeJSUnescape(`8.8.8.0\/24`); got != "8.8.8.0/24" {
		t.Fatalf("target: %q", got)
	}
	if m := pingPeBGPRipeTSRe.FindStringSubmatch(page); m == nil || m[1] != "1798001748" {
		t.Fatalf("ripe timestamp: %v", m)
	}
	meta := parsePingPeBGPRouterMeta([]byte(page), "JP_20")
	if meta.Location != "Japan, Tokyo" || meta.Provider != "AS2914 NTT" {
		t.Fatalf("meta: %+v", meta)
	}
}

func TestPingPeBGPRipeRows(t *testing.T) {
	body := `<tr><td><a target='_blank' href='https://bgp-lg.ping.pe/373/1.1.1.1'>USA, CA, Palo Alto</a></td><td>NTT</td><td style='width:100%'><span style='color:#009000;'><div>Route 1.1.1.0/24 announced by <a href='https://records.ping.pe/AS13335'>AS13335</a> CLOUDFLARENET [ARIN]</div><div>Communities:</div><div></div></span></td></tr>` +
		`<tr><td><a target='_blank' href='https://bgp-lg.ping.pe/813/1.1.1.1'>USA, CA, Palo Alto</a></td><td>Hurricane</td><td><span style='color:#808080'>Router did not respond with valid data.</span></td></tr>`
	rows := pingPeBGPRipeRowRe.FindAllStringSubmatch(body, -1)
	if len(rows) != 2 {
		t.Fatalf("rows: %d", len(rows))
	}
	cells := pingPeBGPTdRe.FindAllStringSubmatch(rows[0][1], -1)
	if len(cells) != 3 {
		t.Fatalf("cells: %d", len(cells))
	}
	if m := pingPeBGPRouterIDRe.FindStringSubmatch(cells[0][1]); m == nil || m[1] != "373" {
		t.Fatalf("router id: %v", m)
	}
	prefix, asn, name, registry, _, _, ok := parsePingPeBGPResultCell(cells[2][1])
	if !ok || prefix != "1.1.1.0/24" || asn != "AS13335" || name != "CLOUDFLARENET" || registry != "ARIN" {
		t.Fatalf("%q %q %q %q %v", prefix, asn, name, registry, ok)
	}
}

func TestNormalizePingPeBGPSource(t *testing.T) {
	cases := []struct {
		in              string
		pingpe, ripe    bool
		wantErr         bool
	}{
		{"", true, true, false},
		{"all", true, true, false},
		{"pingpe", true, false, false},
		{"ping.pe", true, false, false},
		{"RIPE", false, true, false},
		{"ris", false, true, false},
		{"bogus", false, false, true},
	}
	for _, c := range cases {
		p, r, err := normalizePingPeBGPSource(c.in)
		if (err != nil) != c.wantErr || p != c.pingpe || r != c.ripe {
			t.Fatalf("%q => %v %v %v", c.in, p, r, err)
		}
	}
}

func TestFormatPingPeBGP(t *testing.T) {
	out := pingPeBGPOutput{
		Query:   "bgp 1.1.1.1",
		Target:  "1.1.1.1",
		Routers: 2,
		OK:      1,
		Failed:  1,
		Origins: []pingPeBGPOrigin{{Prefix: "1.1.1.0/24", OriginASN: "AS13335", OriginName: "CLOUDFLARENET", Routers: 1}},
		Routes: []pingPeBGPRoute{
			{
				Source: "ping.pe", RouterID: "US_CA_999", Location: "USA, CA, Los Angeles", Provider: "AS1299 Arelion",
				Status: "ok", Prefix: "1.1.1.0/24", OriginASN: "AS13335", OriginName: "CLOUDFLARENET", Registry: "ARIN",
				ASPath:      []pingPeBGPHop{{ASN: "AS1299", Name: "TWELVE99"}, {ASN: "AS13335", Name: "CLOUDFLARENET"}},
				Communities: []string{"1299:4000", "1299:25000"},
			},
			{Source: "ripe", RouterID: "RIPE-373", Location: "USA, CA, Palo Alto", Provider: "NTT", Status: "failed", Message: "Network not found"},
		},
		Notes: []string{"RIPE：ok"},
	}
	text := formatPingPeBGP(out)
	for _, want := range []string{
		"ping.pe BGP 查询 1.1.1.1：2 个路由节点返回结果，1 个成功，1 个失败",
		"起源汇总：1.1.1.0/24 ← AS13335 CLOUDFLARENET（1 个节点）",
		"- ping.pe USA, CA, Los Angeles · AS1299 Arelion [US_CA_999]：1.1.1.0/24 ← AS13335 CLOUDFLARENET [ARIN]；AS Path: AS1299 TWELVE99 > AS13335 CLOUDFLARENET；Communities: 1299:4000 1299:25000",
		"- ripe USA, CA, Palo Alto · NTT [RIPE-373]：Network not found",
		"说明：RIPE：ok",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in:\n%s", want, text)
		}
	}
}
