// Package nodes parses Clash-format proxy subscriptions, filters them to what
// mihomo can run, deduplicates and assigns ASCII-safe unique ids.
package nodes

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Node is one usable proxy from a subscription.
type Node struct {
	ID       string         `json:"name"`      // mihomo proxy name (ASCII-safe, unique)
	OrigName string         `json:"orig_name"` // name as published by the source
	Type     string         `json:"type"`
	Server   string         `json:"server"`
	Port     int            `json:"port"`
	Source   string         `json:"source"`
	Country  string         `json:"country,omitempty"` // 2-letter guess from name or source hint
	Key      string         `json:"-"`                 // dedupe key
	Raw      map[string]any `json:"-"`                 // full proxy mapping for config generation
}

// requiredFields lists the credential fields mihomo needs per proxy type.
// Types absent from the map are dropped.
var requiredFields = map[string][]string{
	"ss":        {"cipher", "password"},
	"ssr":       {"cipher", "password", "protocol", "obfs"},
	"vmess":     {"uuid"},
	"vless":     {"uuid"},
	"trojan":    {"password"},
	"hysteria":  {},
	"hysteria2": {},
	"tuic":      {},
	"anytls":    {"password"},
	"snell":     {"psk"},
	"http":      {},
	"socks5":    {},
	"wireguard": {"private-key", "public-key"},
}

// anyOf lists alternative field spellings accepted for a type.
var anyOf = map[string][]string{
	"hysteria":  {"auth-str", "auth_str", "auth"},
	"hysteria2": {"password", "auth", "auth-str", "auth_str"},
	"tuic":      {"token", "uuid"},
}

// SupportedTypes returns the proxy types this build accepts, sorted.
func SupportedTypes() []string {
	out := make([]string, 0, len(requiredFields))
	for t := range requiredFields {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// Parse decodes a Clash YAML document (or a JSON document wrapping one, as
// returned by the GitHub contents API) and returns the usable nodes for the
// given source name.
func Parse(data []byte, source string) ([]Node, error) {
	var doc struct {
		Proxies []map[string]any `yaml:"proxies"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("yaml: %w", err)
	}
	if len(doc.Proxies) == 0 {
		return nil, fmt.Errorf("no proxies in document")
	}
	hint := sourceCountryHint(source)
	out := make([]Node, 0, len(doc.Proxies))
	for _, m := range doc.Proxies {
		n, ok := build(m, source, hint)
		if ok {
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no usable proxies (%d entries, none matched a supported type)", len(doc.Proxies))
	}
	AssignIDs(out)
	return out, nil
}

// build validates one proxy mapping and normalises the fields mihomo expects.
func build(m map[string]any, source, countryHint string) (Node, bool) {
	if m == nil {
		return Node{}, false
	}
	typ := strings.ToLower(strings.TrimSpace(str(m["type"])))
	req, supported := requiredFields[typ]
	if !supported {
		return Node{}, false
	}
	server := strings.TrimSpace(str(m["server"]))
	if server == "" || strings.ContainsAny(server, " \t\r\n") {
		return Node{}, false
	}
	port := toInt(m["port"])
	if port < 1 || port > 65535 {
		return Node{}, false
	}
	for _, f := range req {
		if strings.TrimSpace(str(m[f])) == "" {
			return Node{}, false
		}
	}
	if alts, ok := anyOf[typ]; ok {
		found := false
		for _, f := range alts {
			if strings.TrimSpace(str(m[f])) != "" {
				found = true
				break
			}
		}
		if !found {
			return Node{}, false
		}
	}
	name := strings.TrimSpace(str(m["name"]))
	if name == "" {
		name = fmt.Sprintf("%s-%s-%d", typ, server, port)
	}

	raw := make(map[string]any, len(m)+3)
	for k, v := range m {
		raw[k] = v
	}
	raw["type"] = typ
	raw["server"] = server
	raw["port"] = port
	raw["name"] = name
	switch typ {
	case "vmess":
		if _, ok := raw["alterId"]; !ok {
			raw["alterId"] = 0
		}
		if strings.TrimSpace(str(raw["cipher"])) == "" {
			raw["cipher"] = "auto"
		}
	case "hysteria":
		if strings.TrimSpace(str(raw["auth-str"])) == "" {
			if v := strings.TrimSpace(str(raw["auth_str"])); v != "" {
				raw["auth-str"] = v
			} else if v := strings.TrimSpace(str(raw["auth"])); v != "" {
				raw["auth-str"] = v
			}
			delete(raw, "auth_str")
		}
	}

	n := Node{
		OrigName: name,
		Type:     typ,
		Server:   server,
		Port:     port,
		Source:   source,
		Country:  guessCountry(name),
		Key:      dedupeKey(raw, typ, server, port),
		Raw:      raw,
	}
	if n.Country == "" {
		n.Country = countryHint
	}
	return n, true
}

// AssignIDs gives every node a unique ASCII-safe id: "<source>/<sanitised name>".
func AssignIDs(list []Node) {
	seen := make(map[string]int, len(list))
	for i := range list {
		base := list[i].Source + "/" + sanitize(list[i].OrigName)
		if len(base) > 72 {
			base = base[:72]
		}
		id := base
		if c := seen[base]; c > 0 {
			id = base + "-" + strconv.Itoa(c+1)
		}
		seen[base]++
		list[i].ID = id
	}
}

// Config returns the mapping to emit for this node in the mihomo config.
func (n Node) Config() map[string]any {
	out := make(map[string]any, len(n.Raw)+1)
	for k, v := range n.Raw {
		out[k] = v
	}
	out["name"] = n.ID
	return out
}

var nonSafe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func sanitize(s string) string {
	s = nonSafe.ReplaceAllString(strings.TrimSpace(s), "_")
	s = strings.Trim(s, "_-")
	if len(s) > 44 {
		s = s[:44]
	}
	if s == "" {
		s = "node"
	}
	return s
}

// dedupeKey identifies a node by endpoint plus a hash of its credential and
// transport fields, so two sources offering the same node collapse.
func dedupeKey(m map[string]any, typ, server string, port int) string {
	fields := []string{
		"uuid", "password", "token", "auth-str", "auth", "private-key", "psk",
		"cipher", "servername", "sni", "network", "path", "host", "flow", "obfs",
	}
	parts := make([]string, 0, len(fields))
	for _, f := range fields {
		if v, ok := m[f]; ok {
			s := strings.TrimSpace(fmt.Sprint(v))
			if s != "" && s != "<nil>" {
				parts = append(parts, f+"="+s)
			}
		}
	}
	sort.Strings(parts)
	h := sha1.Sum([]byte(strings.Join(parts, "|")))
	return typ + "|" + strings.ToLower(server) + "|" + strconv.Itoa(port) + "|" + hex.EncodeToString(h[:8])
}

// SourceNodes is one source's node list, used for capping.
type SourceNodes struct {
	Name  string
	Nodes []Node
}

// Merge concatenates source lists in order, drops duplicates (first wins) and
// caps the total at maxNodes by round-robin across sources, so every source
// keeps a share of the pool.
func Merge(lists []SourceNodes, maxNodes int) []Node {
	seen := make(map[string]bool)
	filtered := make([][]Node, len(lists))
	total := 0
	for i, l := range lists {
		for _, n := range l.Nodes {
			if seen[n.Key] {
				continue
			}
			seen[n.Key] = true
			filtered[i] = append(filtered[i], n)
			total++
		}
	}
	if maxNodes <= 0 || total <= maxNodes {
		out := make([]Node, 0, total)
		for _, l := range filtered {
			out = append(out, l...)
		}
		AssignIDs(out)
		return out
	}
	out := make([]Node, 0, maxNodes)
	idx := make([]int, len(filtered))
	for len(out) < maxNodes {
		progressed := false
		for i := range filtered {
			if idx[i] >= len(filtered[i]) {
				continue
			}
			out = append(out, filtered[i][idx[i]])
			idx[i]++
			progressed = true
			if len(out) >= maxNodes {
				break
			}
		}
		if !progressed {
			break
		}
	}
	AssignIDs(out)
	return out
}

// ISO 3166-1 alpha-2 codes accepted by guessCountry.
var isoCodes = map[string]bool{}

func init() {
	for _, c := range strings.Fields(`AD AE AF AG AI AL AM AO AQ AR AS AT AU AW AX AZ BA BB BD BE BF BG BH BI BJ BL BM BN BO BQ BR BS BT BV BW BY BZ CA CC CD CF CG CH CI CK CL CM CN CO CR CU CV CW CX CY CZ DE DJ DK DM DO DZ EC EE EG EH ER ES ET FI FJ FK FM FO FR GA GB GD GE GF GG GH GI GL GM GN GP GQ GR GS GT GU GW GY HK HM HN HR HT HU ID IE IL IM IN IO IQ IR IS IT JE JM JO JP KE KG KH KI KM KN KP KR KW KY KZ LA LB LC LI LK LR LS LT LU LV LY MA MC MD ME MF MG MH MK ML MM MN MO MP MQ MR MS MT MU MV MW MX MY MZ NA NC NE NF NG NI NL NO NP NR NU NZ OM PA PE PF PG PH PK PL PM PN PR PS PT PW PY QA RE RO RS RU RW SA SB SC SD SE SG SH SI SJ SK SL SM SN SO SR SS ST SV SX SY SZ TC TD TF TG TH TJ TK TL TM TN TO TR TT TV TW TZ UA UG UM US UY UZ VA VC VE VG VI VN VU WF WS YE YT ZA ZM ZW`) {
		isoCodes[c] = true
	}
}

// countryNames maps words commonly found in node names to ISO codes.
var countryNames = map[string]string{
	"united states": "US", "usa": "US", "america": "US", "japan": "JP", "tokyo": "JP",
	"osaka": "JP", "singapore": "SG", "germany": "DE", "frankfurt": "DE",
	"netherlands": "NL", "amsterdam": "NL", "united kingdom": "GB", "england": "GB",
	"london": "GB", "france": "FR", "paris": "FR", "hong kong": "HK", "hongkong": "HK",
	"taiwan": "TW", "korea": "KR", "seoul": "KR", "india": "IN", "mumbai": "IN",
	"indonesia": "ID", "jakarta": "ID", "canada": "CA", "toronto": "CA",
	"australia": "AU", "sydney": "AU", "brazil": "BR", "russia": "RU", "moscow": "RU",
	"turkey": "TR", "istanbul": "TR", "vietnam": "VN", "viet nam": "VN",
	"thailand": "TH", "bangkok": "TH", "malaysia": "MY", "philippines": "PH",
	"poland": "PL", "sweden": "SE", "switzerland": "CH", "finland": "FI",
	"ireland": "IE", "italy": "IT", "spain": "ES", "austria": "AT", "romania": "RO",
	"ukraine": "UA", "china": "CN", "mexico": "MX", "argentina": "AR", "chile": "CL",
	"israel": "IL", "uae": "AE", "emirates": "AE", "saudi": "SA", "egypt": "EG",
	"nigeria": "NG", "south africa": "ZA", "kazakhstan": "KZ", "latvia": "LV",
	"lithuania": "LT", "estonia": "EE", "czech": "CZ", "norway": "NO", "denmark": "DK",
	"belgium": "BE", "portugal": "PT", "greece": "GR", "hungary": "HU", "bulgaria": "BG",
}

var (
	// Regional indicator pair: two adjacent codepoints in U+1F1E6..U+1F1FF.
	flagRe   = regexp.MustCompile(`[\x{1F1E6}-\x{1F1FF}]{2}`)
	isoTokRe = regexp.MustCompile(`(?:^|[^A-Za-z])([A-Z]{2})(?:$|[^A-Za-z])`)
)

// NameHasCountry reports whether name carries an ISO token equal to code,
// e.g. "JP-01", "node_JP" or "🇯🇵 Tokyo".
func NameHasCountry(name, code string) bool {
	code = strings.ToUpper(code)
	if m := flagRe.FindString(name); m != "" {
		r := []rune(m)
		if string([]rune{r[0] - 0x1F1E6 + 'A', r[1] - 0x1F1E6 + 'A'}) == code {
			return true
		}
	}
	for _, m := range isoTokRe.FindAllStringSubmatch(name, -1) {
		if m[1] == code {
			return true
		}
	}
	return false
}

// guessCountry extracts a 2-letter country code from a node name: flag emoji,
// country word, or a standalone ISO code token.
func guessCountry(name string) string {
	if m := flagRe.FindString(name); m != "" {
		r := []rune(m)
		return string([]rune{r[0] - 0x1F1E6 + 'A', r[1] - 0x1F1E6 + 'A'})
	}
	lower := strings.ToLower(name)
	for word, code := range countryNames {
		if strings.Contains(lower, word) {
			return code
		}
	}
	for _, m := range isoTokRe.FindAllStringSubmatch(name, -1) {
		if isoCodes[m[1]] {
			return m[1]
		}
	}
	return ""
}

// sourceCountryHint reads an ISO code from a source name so country
// collections can be added as sources: "au1rxx-jp", "jp-1", "jp_2" or "jp"
// all hint JP.
func sourceCountryHint(source string) string {
	s := strings.ToLower(source)
	if len(s) == 2 && isoCodes[strings.ToUpper(s)] {
		return strings.ToUpper(s)
	}
	if i := strings.IndexAny(s, "-_"); i == 2 && isoCodes[strings.ToUpper(s[:2])] {
		return strings.ToUpper(s[:2])
	}
	if i := strings.LastIndexAny(s, "-_"); i >= 0 && i+3 == len(s) {
		c := strings.ToUpper(s[i+1:])
		if isoCodes[c] {
			return c
		}
	}
	return ""
}

func str(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case fmt.Stringer:
		return x.String()
	default:
		return fmt.Sprint(x)
	}
}

func toInt(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case uint64:
		return int(x)
	case float64:
		return int(x)
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(x))
		if err != nil {
			return 0
		}
		return n
	default:
		return 0
	}
}
