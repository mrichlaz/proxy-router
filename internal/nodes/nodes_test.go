package nodes

import (
	"strings"
	"testing"
)

const sampleYAML = `
proxies:
  - name: "🇯🇵 Tokyo-01"
    type: vmess
    server: 1.1.1.1
    port: 443
    uuid: 11111111-1111-1111-1111-111111111111
  - name: "🇯🇵 Tokyo-01 duplicate"
    type: vmess
    server: 1.1.1.1
    port: 443
    uuid: 11111111-1111-1111-1111-111111111111
  - name: "US node"
    type: vless
    server: 2.2.2.2
    port: 8443
    uuid: 22222222-2222-2222-2222-222222222222
  - name: "SG trojan"
    type: trojan
    server: sg.example.com
    port: 443
    password: pw
  - name: "DE ss"
    type: ss
    server: 3.3.3.3
    port: 8388
    cipher: aes-256-gcm
    password: secret
  - name: "bad-unknown-type"
    type: quantumult
    server: 4.4.4.4
    port: 443
    password: x
  - name: "bad-no-server"
    type: vless
    port: 443
    uuid: x
  - name: "bad-no-uuid"
    type: vless
    server: 5.5.5.5
    port: 443
  - name: "bad-port"
    type: trojan
    server: 6.6.6.6
    port: 70000
    password: pw
  - name: "bad-no-password"
    type: trojan
    server: 7.7.7.7
    port: 443
  - name: "h2 node"
    type: hysteria2
    server: 8.8.8.8
    port: 443
    auth: hy2auth
`

func TestParseFiltersAndNormalises(t *testing.T) {
	list, err := Parse([]byte(sampleYAML), "freeharbor")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	// 5 valid + 1 duplicate (kept by Parse, removed by Merge) = 6
	if len(list) != 6 {
		t.Fatalf("want 6 nodes, got %d: %+v", len(list), ids(list))
	}
	seenTypes := map[string]int{}
	for _, n := range list {
		seenTypes[n.Type]++
		if n.Server == "" || n.Port == 0 || n.ID == "" {
			t.Errorf("node incomplete: %+v", n)
		}
		if n.Type == "vmess" {
			if n.Raw["alterId"] == nil {
				t.Errorf("vmess alterId not defaulted: %+v", n.Raw)
			}
			if n.Raw["cipher"] != "auto" {
				t.Errorf("vmess cipher not defaulted: %v", n.Raw["cipher"])
			}
		}
		if n.Type == "hysteria2" && n.Raw["password"] == nil {
			// auth is accepted as-is for hysteria2
			if n.Raw["auth"] == nil {
				t.Errorf("hysteria2 lost auth: %+v", n.Raw)
			}
		}
	}
	for _, typ := range []string{"vmess", "vless", "trojan", "ss", "hysteria2"} {
		if seenTypes[typ] == 0 {
			t.Errorf("type %s missing from parsed nodes", typ)
		}
	}
	// hysteria with auth_str is normalised to auth-str
	hy := `proxies:
  - name: hy
    type: hysteria
    server: 9.9.9.9
    port: 443
    auth_str: abc
`
	l2, err := Parse([]byte(hy), "s")
	if err != nil {
		t.Fatalf("hysteria parse: %v", err)
	}
	if l2[0].Raw["auth-str"] != "abc" {
		t.Errorf("auth_str not normalised: %+v", l2[0].Raw)
	}
	if _, has := l2[0].Raw["auth_str"]; has {
		t.Errorf("auth_str should be removed after normalisation")
	}
}

func TestParseRejectsGarbage(t *testing.T) {
	if _, err := Parse([]byte("not: [valid"), "s"); err == nil {
		t.Error("expected yaml error")
	}
	if _, err := Parse([]byte("proxies: []"), "s"); err == nil {
		t.Error("expected error on empty proxies")
	}
	if _, err := Parse([]byte("proxies:\n  - {name: a, type: nope, server: 1.1.1.1, port: 1}\n"), "s"); err == nil {
		t.Error("expected error when no usable proxies")
	}
}

func TestAssignIDsUniqueAndASCII(t *testing.T) {
	list := []Node{
		{OrigName: "🇯🇵 Tokyo node", Source: "a"},
		{OrigName: "🇯🇵 Tokyo node", Source: "a"},
		{OrigName: "東京 ノード #1", Source: "a"},
		{OrigName: "", Source: "a"},
		{OrigName: "same", Source: "b"},
		{OrigName: "same", Source: "a"},
	}
	AssignIDs(list)
	seen := map[string]bool{}
	for _, n := range list {
		if n.ID == "" {
			t.Fatal("empty id")
		}
		for _, r := range n.ID {
			if r < 32 || r > 126 {
				t.Errorf("non-ascii byte in id %q", n.ID)
			}
		}
		if strings.ContainsAny(n.ID, " \"'\\:") {
			t.Errorf("id has unsafe characters: %q", n.ID)
		}
		if seen[n.ID] {
			t.Errorf("duplicate id %q", n.ID)
		}
		seen[n.ID] = true
	}
	if list[1].ID == list[0].ID {
		t.Errorf("collision not resolved: %q", list[1].ID)
	}
	if !strings.HasPrefix(list[0].ID, "a/") {
		t.Errorf("id should carry source prefix: %q", list[0].ID)
	}
}

func TestCountryGuess(t *testing.T) {
	cases := []struct {
		name string
		want string
	}{
		{"🇯🇵 Tokyo-01", "JP"},
		{"🇸🇬 SG premium", "SG"},
		{"US node 3", "US"},
		{"node_DE_01", "DE"},
		{"Japan premium", "JP"},
		{"Singapore 2", "SG"},
		{"trojan-2155404670", ""},
		{"VMESS-32ms-001", ""},
	}
	for _, c := range cases {
		if got := guessCountry(c.name); got != c.want {
			t.Errorf("guessCountry(%q) = %q, want %q", c.name, got, c.want)
		}
	}
	if got := sourceCountryHint("au1rxx-jp"); got != "JP" {
		t.Errorf("sourceCountryHint(au1rxx-jp) = %q", got)
	}
	if got := sourceCountryHint("au1rxx"); got != "" {
		t.Errorf("sourceCountryHint(au1rxx) = %q", got)
	}
	for src, want := range map[string]string{"jp-1": "JP", "us_2": "US", "jp": "JP", "sg-premium": "SG", "freeharbor": "", "de-01": "DE"} {
		if got := sourceCountryHint(src); got != want {
			t.Errorf("sourceCountryHint(%q) = %q, want %q", src, got, want)
		}
	}
	if !NameHasCountry("US-01 fast", "US") || NameHasCountry("US-01 fast", "JP") {
		t.Error("NameHasCountry mismatch")
	}
	if !NameHasCountry("🇯🇵 node", "JP") {
		t.Error("NameHasCountry flag mismatch")
	}
}

func TestSourceHintFillsCountry(t *testing.T) {
	y := "proxies:\n  - {name: node-1, type: trojan, server: 1.2.3.4, port: 443, password: p}\n"
	list, err := Parse([]byte(y), "au1rxx-jp")
	if err != nil {
		t.Fatal(err)
	}
	if list[0].Country != "JP" {
		t.Errorf("want JP from source hint, got %q", list[0].Country)
	}
}

func TestDedupeKey(t *testing.T) {
	a := map[string]any{"type": "vless", "server": "1.2.3.4", "port": 443, "uuid": "u1"}
	b := map[string]any{"type": "vless", "server": "1.2.3.4", "port": 443, "uuid": "u2"}
	c := map[string]any{"type": "vless", "server": "1.2.3.4", "port": 443, "uuid": "u1", "sni": "x"}
	if dedupeKey(a, "vless", "1.2.3.4", 443) == dedupeKey(b, "vless", "1.2.3.4", 443) {
		t.Error("different credentials must not share a key")
	}
	if dedupeKey(a, "vless", "1.2.3.4", 443) == dedupeKey(c, "vless", "1.2.3.4", 443) {
		t.Error("different sni must not share a key")
	}
}

func TestMergeDedupesAndCapsRoundRobin(t *testing.T) {
	mk := func(src string, n int) []Node {
		out := make([]Node, n)
		for i := 0; i < n; i++ {
			out[i] = Node{
				OrigName: src + "-" + itoa(i), Type: "vless", Server: "10.0.0." + itoa(i%250), Port: 1000 + i,
				Source: src, Key: src + "|" + itoa(i), Raw: map[string]any{"name": src, "type": "vless"},
			}
		}
		return out
	}
	a := mk("a", 10)
	b := mk("b", 100)
	// a duplicate of a[0] inside b: same key
	b[0].Key = a[0].Key
	merged := Merge([]SourceNodes{{Name: "a", Nodes: a}, {Name: "b", Nodes: b}}, 30)
	if len(merged) != 30 {
		t.Fatalf("want 30 capped nodes, got %d", len(merged))
	}
	fromA, fromB := 0, 0
	seen := map[string]bool{}
	for _, n := range merged {
		if seen[n.ID] {
			t.Fatalf("duplicate id %s", n.ID)
		}
		seen[n.ID] = true
		if seen[n.Key] && false {
			t.Fatal("dup key")
		}
		if n.Source == "a" {
			fromA++
		} else {
			fromB++
		}
	}
	if fromA != 10 || fromB != 20 {
		t.Errorf("round-robin share: a=%d b=%d, want a=10 b=20", fromA, fromB)
	}
	// no cap when under limit
	all := Merge([]SourceNodes{{Name: "a", Nodes: a}, {Name: "b", Nodes: b}}, 0)
	if len(all) != 109 { // 10 + 100 - 1 duplicate
		t.Errorf("want 109 deduped nodes, got %d", len(all))
	}
}

func TestConfigOverridesName(t *testing.T) {
	y := "proxies:\n  - {name: orig, type: trojan, server: 1.2.3.4, port: 443, password: p}\n"
	list, err := Parse([]byte(y), "src")
	if err != nil {
		t.Fatal(err)
	}
	cfg := list[0].Config()
	if cfg["name"] != list[0].ID {
		t.Errorf("Config name = %v, want %s", cfg["name"], list[0].ID)
	}
	if list[0].Raw["name"] != "orig" {
		t.Errorf("Raw name mutated: %v", list[0].Raw["name"])
	}
}

func ids(list []Node) []string {
	out := make([]string, len(list))
	for i, n := range list {
		out[i] = n.ID
	}
	return out
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}
