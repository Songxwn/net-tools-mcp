package main

import (
	"strings"
	"testing"
)

func TestParsePingPeNodes(t *testing.T) {
	page := []byte(`<tr id='ping-CN_930-tr' class='ping-result-row' data-pinger-id='CN_930' data-location='China, Shanghai' data-provider='Tencent'>
<tr id='ping-US_CA_1-tr' data-pinger-id='US_CA_1' data-location='USA, CA, Fremont' data-provider='Hurricane &amp; Co'>`)
	nodes := parsePingPeNodes(page)
	if len(nodes) != 2 {
		t.Fatalf("nodes: %d", len(nodes))
	}
	if nodes["CN_930"].Location != "China, Shanghai" || nodes["CN_930"].Provider != "Tencent" {
		t.Fatalf("cn: %+v", nodes["CN_930"])
	}
	if nodes["US_CA_1"].Provider != "Hurricane & Co" {
		t.Fatalf("us provider: %q", nodes["US_CA_1"].Provider)
	}
}

func TestPingPeFilterAndRegion(t *testing.T) {
	terms := parsePingPeFilter("CN, hk，Tencent;电信")
	if len(terms) != 4 {
		t.Fatalf("terms: %v", terms)
	}
	meta := pingPeNodeMeta{Location: "China, Shanghai", Provider: "Tencent"}
	if !matchPingPeNode("CN_930", meta, terms) {
		t.Fatal("expected match on CN/Tencent")
	}
	if matchPingPeNode("US_CA_1", pingPeNodeMeta{Location: "USA, CA", Provider: "Google"}, []string{"cn"}) {
		t.Fatal("unexpected match")
	}
	if pingPeRegionOf("China, Shanghai") != "China" || pingPeRegionOf("Hong Kong") != "Hong Kong" || pingPeRegionOf("") != "Unknown" {
		t.Fatal("region parsing")
	}
}

func TestParsePingPeDigText(t *testing.T) {
	raw := `<span style='color:#009000'>example.com.&#9;&#9;114&#9;IN&#9;MX&#9;0 . [33 ms]</span>`
	answer, ms := parsePingPeDigText(raw)
	if ms != 33 {
		t.Fatalf("ms: %v", ms)
	}
	if answer != "example.com. 114 IN MX 0 ." {
		t.Fatalf("answer: %q", answer)
	}
	clean := cleanPingPeHTML("1.  <a href='#'><span>192.168.1.1</span></a>  0.0%  20\n")
	if !strings.Contains(clean, "192.168.1.1") || strings.Contains(clean, "<") {
		t.Fatalf("clean: %q", clean)
	}
}

func TestValidatePingPeTarget(t *testing.T) {
	if h, err := validatePingPeTarget(" example.com ", true); err != nil || h != "example.com" {
		t.Fatalf("%q %v", h, err)
	}
	if _, err := validatePingPeTarget("2001:db8::1", false); err == nil {
		t.Fatal("colon accepted without allowColon")
	}
	if _, err := validatePingPeTarget("-bad", true); err == nil {
		t.Fatal("leading dash accepted")
	}
	if _, err := validatePingPeTarget("a b", true); err == nil {
		t.Fatal("space accepted")
	}
}

func TestSummarizePingPePing(t *testing.T) {
	task := &pingPeTask{
		query:      "ping example.com",
		targetHost: "example.com",
		targetIP:   "93.184.216.34",
		nodes: map[string]pingPeNodeMeta{
			"US_1": {Location: "USA, CA, Fremont", Provider: "Hurricane"},
			"CN_1": {Location: "China, Shanghai", Provider: "Tencent"},
			"CN_2": {Location: "China, Beijing", Provider: "Aliyun"},
		},
	}
	ids := []string{"CN_1", "CN_2", "US_1"}
	samples := map[string]map[int64]pingPePingSample{
		"US_1": {
			1: {valid: true, ms: 100},
			2: {valid: true, ms: 120},
		},
		"CN_1": {
			1: {valid: true, ms: 30},
			2: {timeout: true},
		},
		"CN_2": {},
	}
	out := summarizePingPePing(task, ids, samples, 2)
	if out.TotalNodes != 3 || out.Responded != 2 || out.TimedOut != 0 || out.Pending != 1 {
		t.Fatalf("%+v", out)
	}
	if len(out.Nodes) != 2 || !out.Truncated {
		t.Fatalf("limit: %+v", out.Nodes)
	}
	if out.Nodes[0].NodeID != "CN_1" || out.Nodes[0].LossPct != 50 || out.Nodes[0].AvgMS != 30 {
		t.Fatalf("first node: %+v", out.Nodes[0])
	}
	if out.Nodes[1].NodeID != "US_1" || out.Nodes[1].AvgMS != 110 || out.Nodes[1].BestMS != 100 || out.Nodes[1].WorstMS != 120 || out.Nodes[1].LastMS != 120 {
		t.Fatalf("second node: %+v", out.Nodes[1])
	}
	if len(out.Regions) != 2 || out.Regions[0].Region != "China" || out.Regions[0].Nodes != 2 || out.Regions[0].Reachable != 1 || out.Regions[0].Pending != 1 {
		t.Fatalf("regions: %+v", out.Regions)
	}
	if !strings.Contains(formatPingPePing(out), "ping.pe 全球 Ping example.com") {
		t.Fatal("format output")
	}
}
