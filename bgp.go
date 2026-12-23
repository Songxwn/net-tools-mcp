package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type pingPeBGPRouterToken struct {
	Token     string `json:"token"`
	Timestamp int64  `json:"timestamp"`
}

type pingPeBGPHop struct {
	ASN  string `json:"asn" jsonschema:"AS 号，如 AS1299"`
	Name string `json:"name,omitempty" jsonschema:"AS 名称"`
}

type pingPeBGPRoute struct {
	Source      string          `json:"source" jsonschema:"数据来源：ping.pe 或 ripe"`
	RouterID    string          `json:"router_id,omitempty" jsonschema:"路由节点 ID"`
	Location    string          `json:"location,omitempty" jsonschema:"节点地区"`
	Provider    string          `json:"provider,omitempty" jsonschema:"节点运营商"`
	Status      string          `json:"status" jsonschema:"ok 或 failed"`
	Prefix      string          `json:"prefix,omitempty" jsonschema:"通告的网段前缀"`
	OriginASN   string          `json:"origin_asn,omitempty" jsonschema:"起源 AS 号"`
	OriginName  string          `json:"origin_name,omitempty" jsonschema:"起源 AS 名称"`
	Registry    string          `json:"registry,omitempty" jsonschema:"注册机构，如 ARIN、RIPE"`
	ASPath      []pingPeBGPHop  `json:"as_path,omitempty" jsonschema:"AS 路径，从对端到起源"`
	Communities []string        `json:"communities,omitempty" jsonschema:"BGP Communities"`
	Message     string          `json:"message,omitempty" jsonschema:"失败或未返回路由时的说明"`
}

type pingPeBGPOrigin struct {
	Prefix     string `json:"prefix" jsonschema:"通告的网段前缀"`
	OriginASN  string `json:"origin_asn" jsonschema:"起源 AS 号"`
	OriginName string `json:"origin_name,omitempty" jsonschema:"起源 AS 名称"`
	Routers    int    `json:"routers" jsonschema:"返回该起源的路由节点数"`
}

type pingPeBGPOutput struct {
	Query   string            `json:"query" jsonschema:"执行的查询命令"`
	Target  string            `json:"target" jsonschema:"查询目标（域名会显示解析后的地址）"`
	Routers int               `json:"routers" jsonschema:"返回结果的路由节点总数（含失败）"`
	OK      int               `json:"ok" jsonschema:"成功返回路由的节点数"`
	Failed  int               `json:"failed" jsonschema:"未返回路由或查询失败的节点数"`
	Prefixes []string         `json:"prefixes,omitempty" jsonschema:"涉及的网段前缀"`
	Origins []pingPeBGPOrigin `json:"origins,omitempty" jsonschema:"按前缀和起源 AS 汇总"`
	Routes  []pingPeBGPRoute  `json:"routes" jsonschema:"各路由节点的明细"`
	Truncated bool            `json:"truncated,omitempty" jsonschema:"路由明细是否因 limit 截断"`
	Notes   []string          `json:"notes,omitempty" jsonschema:"补充说明，如 RIPE 查询失败原因"`
}

type pingPeBGPInput struct {
	Host    string `json:"host" jsonschema:"要查询的 IP、CIDR 网段（如 8.8.8.0/24）或域名"`
	Source  string `json:"source,omitempty" jsonschema:"数据源：all（默认，ping.pe 路由器加 RIPE RIS）、pingpe（只用 ping.pe 路由器）、ripe（只用 RIPE RIS）"`
	Filter  string `json:"filter,omitempty" jsonschema:"可选，按路由节点 ID、地区或运营商关键词过滤，多个关键词用逗号分隔（任一匹配），不区分大小写，如 US,Hurricane,NTT"`
	Limit   int    `json:"limit,omitempty" jsonschema:"返回的路由明细上限，1 到 200，默认 30"`
	WaitSec int    `json:"wait_sec,omitempty" jsonschema:"等待查询结果的最长秒数，5 到 40，默认 15"`
}

var (
	pingPeBGPRoutersRe  = regexp.MustCompile(`(?s)const bgpRouters\s*=\s*(\[.*?\])\s*;`)
	pingPeBGPRouterTgtRe = regexp.MustCompile(`const bgpLookupTarget\s*=\s*"([^"]+)"`)
	pingPeBGPTokensRe   = regexp.MustCompile(`(?s)const tokens\s*=\s*(\{.*?\})\s*;`)
	pingPeBGPRipeTgtRe  = regexp.MustCompile(`const ripeBgpLookupTarget\s*=\s*"([^"]+)"`)
	pingPeBGPRipeTokRe  = regexp.MustCompile(`const ripeBgpLookupToken\s*=\s*"([^"]+)"`)
	pingPeBGPRipeTSRe   = regexp.MustCompile(`timestamp=(\d+)&show_all=`)
	pingPeBGPAnnounceRe = regexp.MustCompile(`(?s)Route\s+(\S+)\s+announced by\s*<a[^>]*>\s*AS(\d+)\s*</a>(.*?)</div>`)
	pingPeBGPHopRe      = regexp.MustCompile(`(?s)<div[^>]*min-width:\s*0[^>]*>\s*<div>\s*<a[^>]*>\s*(\d+)\s*</a>\s*</div>\s*<div[^>]*>\s*([^<]*?)\s*</div>`)
	pingPeBGPCommRe     = regexp.MustCompile(`(?s)Communities:\s*</div>\s*<div[^>]*>(.*?)</div>`)
	pingPeBGPRipeRowRe  = regexp.MustCompile(`(?s)<tr[^>]*>(.*?)</tr>`)
	pingPeBGPTdRe       = regexp.MustCompile(`(?s)<td[^>]*>(.*?)</td>`)
	pingPeBGPRouterIDRe = regexp.MustCompile(`bgp-lg\.ping\.pe/(\d+)/`)
	pingPeBGPRegRe      = regexp.MustCompile(`\[([A-Za-z0-9_-]+)\]\s*$`)
)

func pingPeJSUnescape(s string) string {
	s = strings.ReplaceAll(s, `\/`, `/`)
	return html.UnescapeString(s)
}

func cleanPingPeInlineHTML(raw string) string {
	s := pingPeTagRe.ReplaceAllString(raw, " ")
	s = html.UnescapeString(s)
	return strings.Join(strings.Fields(s), " ")
}

func parsePingPeBGPRouterMeta(page []byte, id string) pingPeNodeMeta {
	meta := pingPeNodeMeta{}
	q := regexp.QuoteMeta(id)
	locRe := regexp.MustCompile(`(?s)<td[^>]*id=['"]bgp-` + q + `-location['"][^>]*>(.*?)</td>`)
	if m := locRe.FindSubmatch(page); m != nil {
		meta.Location = cleanPingPeInlineHTML(string(m[1]))
	}
	provRe := regexp.MustCompile(`(?s)<td[^>]*id=['"]bgp-` + q + `-provider['"][^>]*>(.*?)</td>`)
	if m := provRe.FindSubmatch(page); m != nil {
		meta.Provider = cleanPingPeInlineHTML(string(m[1]))
	}
	return meta
}

func parsePingPeBGPResultCell(raw string) (prefix, originASN, originName, registry string, path []pingPeBGPHop, communities []string, ok bool) {
	m := pingPeBGPAnnounceRe.FindStringSubmatch(raw)
	if m == nil {
		return
	}
	prefix = strings.TrimSpace(m[1])
	originASN = "AS" + m[2]
	rest := cleanPingPeInlineHTML(m[3])
	if rm := pingPeBGPRegRe.FindStringSubmatch(rest); rm != nil {
		registry = strings.ToUpper(rm[1])
		rest = strings.TrimSpace(pingPeBGPRegRe.ReplaceAllString(rest, ""))
	}
	originName = rest
	if idx := strings.Index(raw, "AS path:"); idx >= 0 {
		section := raw[idx:]
		if cidx := strings.Index(section, "Communities:"); cidx >= 0 {
			section = section[:cidx]
		}
		for _, hm := range pingPeBGPHopRe.FindAllStringSubmatch(section, -1) {
			name := html.UnescapeString(strings.TrimSpace(hm[2]))
			path = append(path, pingPeBGPHop{ASN: "AS" + hm[1], Name: name})
		}
	}
	if cm := pingPeBGPCommRe.FindStringSubmatch(raw); cm != nil {
		txt := cleanPingPeInlineHTML(cm[1])
		if txt != "" && !strings.EqualFold(txt, "none") {
			seen := make(map[string]bool)
			for _, c := range strings.Fields(txt) {
				if !seen[c] {
					seen[c] = true
					communities = append(communities, c)
				}
			}
		}
	}
	ok = true
	return
}

type pingPeBGPPage struct {
	Base       string
	FinalURL   string
	Target     string
	Routers    []string
	Tokens     map[string]pingPeBGPRouterToken
	RipeTarget string
	RipeToken  string
	RipeTS     int64
	Nodes      map[string]pingPeNodeMeta
}

func pingPeLoadBGPPage(ctx context.Context, cookie, host string) (pingPeBGPPage, error) {
	escaped := (&url.URL{Path: "/bgp " + host}).EscapedPath()
	pageURL := pingPeBaseURL + escaped + "?browsercheck=ok"
	body, finalURL, status, err := pingPeDo(ctx, http.MethodGet, pageURL, cookie, nil, nil)
	if err != nil {
		return pingPeBGPPage{}, err
	}
	if status == http.StatusNotFound {
		return pingPeBGPPage{}, fmt.Errorf("ping.pe 未找到目标：%s", host)
	}
	if status != http.StatusOK {
		return pingPeBGPPage{}, fmt.Errorf("打开 ping.pe BGP 查询页返回 HTTP %d", status)
	}
	if finalURL == nil {
		return pingPeBGPPage{}, errors.New("ping.pe BGP 查询页缺少最终地址")
	}
	page := pingPeBGPPage{
		Base:     finalURL.Scheme + "://" + finalURL.Host,
		FinalURL: finalURL.String(),
		Tokens:   make(map[string]pingPeBGPRouterToken),
		Nodes:    make(map[string]pingPeNodeMeta),
	}
	if m := pingPeBGPRoutersRe.FindSubmatch(body); m != nil {
		_ = json.Unmarshal(m[1], &page.Routers)
	}
	if m := pingPeBGPTokensRe.FindSubmatch(body); m != nil {
		_ = json.Unmarshal(m[1], &page.Tokens)
	}
	if m := pingPeBGPRouterTgtRe.FindSubmatch(body); m != nil {
		page.Target = pingPeJSUnescape(string(m[1]))
	}
	if m := pingPeBGPRipeTgtRe.FindSubmatch(body); m != nil {
		page.RipeTarget = pingPeJSUnescape(string(m[1]))
	}
	if m := pingPeBGPRipeTokRe.FindSubmatch(body); m != nil {
		page.RipeToken = string(m[1])
	}
	if m := pingPeBGPRipeTSRe.FindSubmatch(body); m != nil {
		page.RipeTS, _ = strconv.ParseInt(string(m[1]), 10, 64)
	}
	if page.Target == "" {
		page.Target = page.RipeTarget
	}
	if page.Target == "" {
		page.Target = strings.TrimPrefix(finalURL.Path, "/")
	}
	for _, id := range page.Routers {
		page.Nodes[id] = parsePingPeBGPRouterMeta(body, id)
	}
	if len(page.Routers) == 0 && page.RipeToken == "" {
		if strings.Contains(string(body), "Unable to validate browser") {
			return pingPeBGPPage{}, errors.New("ping.pe 浏览器校验失败")
		}
		return pingPeBGPPage{}, errors.New("ping.pe BGP 查询页未返回路由节点")
	}
	return page, nil
}

func pingPeFetchBGPRouter(ctx context.Context, page pingPeBGPPage, cookie, routerID, target string) pingPeBGPRoute {
	token, ok := page.Tokens[routerID]
	if !ok || token.Token == "" {
		return pingPeBGPRoute{Source: "ping.pe", RouterID: routerID, Status: "failed", Message: "缺少路由器令牌"}
	}
	params := url.Values{}
	params.Set("bgp_router_id", routerID)
	params.Set("query", target)
	params.Set("token", token.Token)
	params.Set("timestamp", strconv.FormatInt(token.Timestamp, 10))
	rawURL := page.Base + "/ajax_getBgpLookupResult.php?" + params.Encode()
	body, _, status, err := pingPeDo(ctx, http.MethodGet, rawURL, cookie, nil, map[string]string{
		"X-Requested-With": "XMLHttpRequest",
		"Referer":          page.FinalURL,
	})
	meta := page.Nodes[routerID]
	route := pingPeBGPRoute{Source: "ping.pe", RouterID: routerID, Location: meta.Location, Provider: meta.Provider, Status: "failed"}
	if err != nil {
		route.Message = err.Error()
		return route
	}
	if status != http.StatusOK {
		route.Message = fmt.Sprintf("HTTP %d：%s", status, truncate(cleanPingPeInlineHTML(string(body)), 160))
		return route
	}
	prefix, asn, name, registry, path, communities, ok := parsePingPeBGPResultCell(string(body))
	if !ok {
		route.Message = truncate(cleanPingPeInlineHTML(string(body)), 200)
		if route.Message == "" {
			route.Message = "未返回路由"
		}
		return route
	}
	route.Status = "ok"
	route.Prefix = prefix
	route.OriginASN = asn
	route.OriginName = name
	route.Registry = registry
	route.ASPath = path
	route.Communities = communities
	return route
}

func pingPeFetchBGPRipe(ctx context.Context, page pingPeBGPPage, cookie string) ([]pingPeBGPRoute, string) {
	if page.RipeToken == "" || page.RipeTS == 0 {
		return nil, ""
	}
	target := page.RipeTarget
	if target == "" {
		target = page.Target
	}
	params := url.Values{}
	params.Set("query", target)
	params.Set("token", page.RipeToken)
	params.Set("timestamp", strconv.FormatInt(page.RipeTS, 10))
	params.Set("show_all", "")
	rawURL := page.Base + "/ajax_getRipeBgpLookupResult.php?" + params.Encode()
	var body []byte
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 && !pingPeSleep(ctx, 1500*time.Millisecond) {
			return nil, "RIPE 查询超时"
		}
		b, _, status, err := pingPeDo(ctx, http.MethodGet, rawURL, cookie, nil, map[string]string{
			"X-Requested-With": "XMLHttpRequest",
			"Referer":          page.FinalURL,
		})
		if err != nil {
			if attempt == 1 {
				return nil, "RIPE 查询失败：" + err.Error()
			}
			continue
		}
		if status != http.StatusOK {
			if attempt == 1 {
				return nil, fmt.Sprintf("RIPE 查询返回 HTTP %d：%s", status, truncate(cleanPingPeInlineHTML(string(b)), 160))
			}
			continue
		}
		trimmed := strings.TrimSpace(string(b))
		if !strings.HasPrefix(trimmed, "<tr") {
			if attempt == 1 {
				return nil, "RIPE：" + truncate(cleanPingPeInlineHTML(trimmed), 200)
			}
			continue
		}
		body = b
		break
	}
	rows := pingPeBGPRipeRowRe.FindAllStringSubmatch(string(body), -1)
	routes := make([]pingPeBGPRoute, 0, len(rows))
	for _, row := range rows {
		cells := pingPeBGPTdRe.FindAllStringSubmatch(row[1], -1)
		if len(cells) < 3 {
			continue
		}
		loc := cleanPingPeInlineHTML(cells[0][1])
		provider := cleanPingPeInlineHTML(cells[1][1])
		cell := cells[2][1]
		routerID := ""
		if m := pingPeBGPRouterIDRe.FindStringSubmatch(cells[0][1]); m != nil {
			routerID = "RIPE-" + m[1]
		}
		route := pingPeBGPRoute{Source: "ripe", RouterID: routerID, Location: loc, Provider: provider, Status: "failed"}
		prefix, asn, name, registry, path, communities, ok := parsePingPeBGPResultCell(cell)
		if !ok {
			route.Message = truncate(cleanPingPeInlineHTML(cell), 200)
			if route.Message == "" {
				route.Message = "未返回路由"
			}
			routes = append(routes, route)
			continue
		}
		route.Status = "ok"
		route.Prefix = prefix
		route.OriginASN = asn
		route.OriginName = name
		route.Registry = registry
		route.ASPath = path
		route.Communities = communities
		routes = append(routes, route)
	}
	return routes, ""
}

func normalizePingPeBGPSource(source string) (usePingPe, useRipe bool, err error) {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "", "all", "both":
		return true, true, nil
	case "pingpe", "ping.pe", "ping_pe":
		return true, false, nil
	case "ripe", "ris":
		return false, true, nil
	default:
		return false, false, fmt.Errorf("不支持的 source：%s，可用 all、pingpe、ripe", source)
	}
}

func lookupPingPeBGP(ctx context.Context, in pingPeBGPInput) (pingPeBGPOutput, error) {
	host := strings.TrimSpace(in.Host)
	if host == "" {
		return pingPeBGPOutput{}, errors.New("host 不能为空")
	}
	if len(host) > 253 {
		return pingPeBGPOutput{}, errors.New("host 过长")
	}
	if strings.HasPrefix(host, "-") {
		return pingPeBGPOutput{}, errors.New("host 不能以 - 开头")
	}
	for _, r := range host {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' || r == ':' || r == '/'
		if !ok {
			return pingPeBGPOutput{}, fmt.Errorf("host 包含非法字符：%q", r)
		}
	}
	usePingPe, useRipe, err := normalizePingPeBGPSource(in.Source)
	if err != nil {
		return pingPeBGPOutput{}, err
	}
	limit := normalizePingPeInt(in.Limit, 30, 1, 200)
	waitSec := normalizePingPeInt(in.WaitSec, 15, 5, 40)

	waitCtx, cancel := context.WithTimeout(ctx, time.Duration(waitSec)*time.Second)
	defer cancel()

	cookie, err := pingPeGetCookie(waitCtx)
	if err != nil {
		return pingPeBGPOutput{}, err
	}
	page, err := pingPeLoadBGPPage(waitCtx, cookie, host)
	if err != nil {
		pingPeResetCookie()
		cookie, err = pingPeGetCookie(waitCtx)
		if err != nil {
			return pingPeBGPOutput{}, err
		}
		page, err = pingPeLoadBGPPage(waitCtx, cookie, host)
		if err != nil {
			return pingPeBGPOutput{}, err
		}
	}

	terms := parsePingPeFilter(in.Filter)
	routerIDs := make([]string, 0, len(page.Routers))
	if usePingPe {
		for _, id := range page.Routers {
			if matchPingPeNode(id, page.Nodes[id], terms) {
				routerIDs = append(routerIDs, id)
			}
		}
	}

	type fetchResult struct {
		route  pingPeBGPRoute
		isRipe bool
	}
	results := make(chan fetchResult, len(routerIDs)+1)
	var wg sync.WaitGroup
	for _, id := range routerIDs {
		wg.Add(1)
		go func(routerID string) {
			defer wg.Done()
			results <- fetchResult{route: pingPeFetchBGPRouter(waitCtx, page, cookie, routerID, page.Target)}
		}(id)
	}
	if useRipe {
		wg.Add(1)
		go func() {
			defer wg.Done()
			routes, note := pingPeFetchBGPRipe(waitCtx, page, cookie)
			if note != "" {
				results <- fetchResult{route: pingPeBGPRoute{Source: "ripe", Status: "failed", Message: note}, isRipe: true}
				return
			}
			for _, r := range routes {
				results <- fetchResult{route: r, isRipe: true}
			}
		}()
	}
	go func() {
		wg.Wait()
		close(results)
	}()

	var pingRoutes, ripeRoutes []pingPeBGPRoute
	var notes []string
	for fr := range results {
		if fr.isRipe {
			if fr.route.RouterID == "" {
				if fr.route.Message != "" {
					notes = append(notes, fr.route.Message)
				} else if fr.route.Status == "ok" {
					ripeRoutes = append(ripeRoutes, fr.route)
				}
				continue
			}
			if !matchPingPeNode(fr.route.RouterID, pingPeNodeMeta{Location: fr.route.Location, Provider: fr.route.Provider}, terms) {
				continue
			}
			ripeRoutes = append(ripeRoutes, fr.route)
			continue
		}
		pingRoutes = append(pingRoutes, fr.route)
	}
	if len(terms) > 0 && len(pingRoutes) == 0 && len(ripeRoutes) == 0 {
		return pingPeBGPOutput{}, fmt.Errorf("没有匹配过滤条件 %q 的 ping.pe 路由节点", in.Filter)
	}
	if len(pingRoutes) == 0 && len(ripeRoutes) == 0 && len(notes) == 0 {
		if waitCtx.Err() != nil && ctx.Err() == nil && len(pingRoutes)+len(ripeRoutes) == 0 {
			return pingPeBGPOutput{}, fmt.Errorf("ping.pe BGP 查询在 %d 秒内未返回任何结果", waitSec)
		}
		return pingPeBGPOutput{}, errors.New("ping.pe BGP 查询未返回任何结果")
	}

	sortRoutes := func(rs []pingPeBGPRoute) {
		sort.Slice(rs, func(i, j int) bool {
			oi := rs[i].Status == "ok"
			oj := rs[j].Status == "ok"
			if oi != oj {
				return oi
			}
			if rs[i].Status == "ok" && rs[i].Prefix != rs[j].Prefix {
				return rs[i].Prefix < rs[j].Prefix
			}
			if rs[i].Status == "ok" && rs[i].OriginASN != rs[j].OriginASN {
				return rs[i].OriginASN < rs[j].OriginASN
			}
			return rs[i].RouterID < rs[j].RouterID
		})
	}
	sortRoutes(pingRoutes)
	sortRoutes(ripeRoutes)

	out := pingPeBGPOutput{
		Query:   "bgp " + host,
		Target:  page.Target,
		Notes:   notes,
	}
	allRoutes := make([]pingPeBGPRoute, 0, len(pingRoutes)+len(ripeRoutes))
	allRoutes = append(allRoutes, pingRoutes...)
	allRoutes = append(allRoutes, ripeRoutes...)
	if len(allRoutes) == 0 {
		if len(notes) > 0 {
			return out, errors.New("ping.pe BGP 查询失败：" + strings.Join(notes, "；"))
		}
		return out, errors.New("ping.pe BGP 查询未返回任何路由节点")
	}

	prefixSet := make(map[string]bool)
	type originKey struct{ prefix, asn string }
	originAcc := make(map[originKey]*pingPeBGPOrigin)
	for _, r := range allRoutes {
		out.Routers++
		if r.Status == "ok" {
			out.OK++
			prefixSet[r.Prefix] = true
			k := originKey{r.Prefix, r.OriginASN}
			acc := originAcc[k]
			if acc == nil {
				acc = &pingPeBGPOrigin{Prefix: r.Prefix, OriginASN: r.OriginASN, OriginName: r.OriginName}
				originAcc[k] = acc
			}
			acc.Routers++
		} else {
			out.Failed++
		}
	}
	for p := range prefixSet {
		out.Prefixes = append(out.Prefixes, p)
	}
	sort.Strings(out.Prefixes)
	origins := make([]pingPeBGPOrigin, 0, len(originAcc))
	for _, acc := range originAcc {
		origins = append(origins, *acc)
	}
	sort.Slice(origins, func(i, j int) bool {
		if origins[i].Routers != origins[j].Routers {
			return origins[i].Routers > origins[j].Routers
		}
		if origins[i].Prefix != origins[j].Prefix {
			return origins[i].Prefix < origins[j].Prefix
		}
		return origins[i].OriginASN < origins[j].OriginASN
	})
	out.Origins = origins
	if len(allRoutes) > limit {
		out.Truncated = true
		allRoutes = allRoutes[:limit]
	}
	out.Routes = allRoutes
	return out, nil
}

func formatPingPeBGP(out pingPeBGPOutput) string {
	var b strings.Builder
	target := out.Target
	if target == "" {
		target = out.Query
	}
	fmt.Fprintf(&b, "ping.pe BGP 查询 %s：%d 个路由节点返回结果，%d 个成功，%d 个失败", target, out.Routers, out.OK, out.Failed)
	if len(out.Origins) > 0 {
		parts := make([]string, 0, len(out.Origins))
		for _, o := range out.Origins {
			s := fmt.Sprintf("%s ← %s", o.Prefix, o.OriginASN)
			if o.OriginName != "" {
				s += " " + o.OriginName
			}
			s += fmt.Sprintf("（%d 个节点）", o.Routers)
			parts = append(parts, s)
		}
		b.WriteString("\n起源汇总：")
		b.WriteString(strings.Join(parts, "；"))
	}
	if len(out.Routes) > 0 {
		b.WriteString("\n路由明细：")
		for _, r := range out.Routes {
			label := r.Source
			desc := strings.TrimSpace(r.Location)
			if r.Provider != "" {
				if desc != "" {
					desc += " · "
				}
				desc += r.Provider
			}
			if desc != "" {
				label += " " + desc
			}
			if r.RouterID != "" {
				label += " [" + r.RouterID + "]"
			}
			if r.Status != "ok" {
				fmt.Fprintf(&b, "\n- %s：%s", label, r.Message)
				continue
			}
			line := fmt.Sprintf("\n- %s：%s ← %s", label, r.Prefix, r.OriginASN)
			if r.OriginName != "" {
				line += " " + r.OriginName
			}
			if r.Registry != "" {
				line += " [" + r.Registry + "]"
			}
			if len(r.ASPath) > 0 {
				hops := make([]string, 0, len(r.ASPath))
				for _, h := range r.ASPath {
					if h.Name != "" {
						hops = append(hops, h.ASN+" "+h.Name)
					} else {
						hops = append(hops, h.ASN)
					}
				}
				line += "；AS Path: " + strings.Join(hops, " > ")
			}
			if len(r.Communities) > 0 {
				line += "；Communities: " + strings.Join(r.Communities, " ")
			}
			b.WriteString(line)
		}
		if out.Truncated {
			b.WriteString("\n（路由明细已按 limit 截断，可调整 filter 或 limit 查看更多）")
		}
	}
	if len(out.Notes) > 0 {
		b.WriteString("\n说明：" + strings.Join(out.Notes, "；"))
	}
	return b.String()
}

func pingPeBGPTool(ctx context.Context, _ *mcp.CallToolRequest, in pingPeBGPInput) (*mcp.CallToolResult, pingPeBGPOutput, error) {
	out, err := lookupPingPeBGP(ctx, in)
	if err != nil {
		return nil, pingPeBGPOutput{}, err
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: formatPingPeBGP(out)}},
	}, out, nil
}
