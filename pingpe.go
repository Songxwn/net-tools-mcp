package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	pingPeBaseURL        = "https://ping.pe"
	pingPeUserAgent      = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"
	pingPePollInterval   = 2 * time.Second
	pingPeRequestTimeout = 15 * time.Second
	pingPeStopTimeout    = 5 * time.Second
)

var (
	pingPeAntifloodMu sync.Mutex
	pingPeAntiflood   string
)

var (
	pingPeAntifloodRe = regexp.MustCompile(`antiflood=([0-9a-f]+)`)
	pingPeTokenRe     = regexp.MustCompile(`var taskStartToken = "([^"]+)"`)
	pingPeQueryRe     = regexp.MustCompile(`var taskStartQuery = "([^"]+)"`)
	pingPeRowRe       = regexp.MustCompile(`(?i)<tr[^>]*data-pinger-id='([^']+)'[^>]*>`)
	pingPeLocationRe  = regexp.MustCompile(`data-location='([^']*)'`)
	pingPeProviderRe  = regexp.MustCompile(`data-provider='([^']*)'`)
	pingPeTagRe       = regexp.MustCompile(`<[^>]+>`)
	pingPeLatencyRe   = regexp.MustCompile(`\[\s*(\d+(?:\.\d+)?)\s*ms\s*\]`)
	pingPeSpacesRe    = regexp.MustCompile(`[ \t]+`)
)

type pingPeNodeMeta struct {
	Location string
	Provider string
}

type pingPePage struct {
	Base     string
	FinalURL string
	Query    string
	Token    string
	Nodes    map[string]pingPeNodeMeta
}

type pingPeStartResp struct {
	OK              bool   `json:"ok"`
	Error           string `json:"error"`
	Command         string `json:"command"`
	Query           string `json:"query"`
	UnderstoodQuery string `json:"understood_query"`
	Data            struct {
		StreamID           string `json:"stream_id"`
		StreamIDMTR        string `json:"stream_id_mtr"`
		IntervalS          int    `json:"interval_s"`
		IntervalSMTR       int    `json:"interval_s_mtr"`
		PingerCount        int    `json:"pinger_count"`
		IPv6Mode           int    `json:"ipv6_mode"`
		TargetHost         string `json:"target_host"`
		TargetHostResolved string `json:"target_host_resolved"`
		TargetPort         int    `json:"target_port"`
		TargetType         string `json:"target_type"`
		TargetNameserver   string `json:"target_nameserver"`
	} `json:"data"`
}

type pingPePollItem struct {
	NodeID      string `json:"node_id"`
	TimestampMS int64  `json:"timestamp_ms"`
	Result      int64  `json:"result"`
	ResultText  string `json:"result_text"`
}

type pingPePollResp struct {
	Data  []pingPePollItem `json:"data"`
	State struct {
		OutstandingNodeCount int `json:"outstandingNodeCount"`
	} `json:"state"`
}

type pingPeTask struct {
	cookie      string
	base        string
	query       string
	command     string
	targetHost  string
	targetIP    string
	targetPort  int
	targetType  string
	nameserver  string
	ipv6        bool
	streamID    string
	streamIDMTR string
	nodes       map[string]pingPeNodeMeta
}

func (t *pingPeTask) close() {
	pingPeStop(t.base, t.cookie, t.streamID)
	pingPeStop(t.base, t.cookie, t.streamIDMTR)
}

func pingPeDo(ctx context.Context, method, rawURL, cookie string, form url.Values, headers map[string]string) ([]byte, *url.URL, int, error) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return nil, nil, 0, err
	}
	req.Header.Set("User-Agent", pingPeUserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/json;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	if cookie != "" {
		req.Header.Set("Cookie", "antiflood="+cookie)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := &http.Client{
		Timeout: pingPeRequestTimeout,
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("ping.pe 重定向过多")
			}
			host := strings.ToLower(r.URL.Hostname())
			r.Header.Set("User-Agent", pingPeUserAgent)
			if cookie != "" && (host == "ping.pe" || strings.HasSuffix(host, ".ping.pe")) {
				r.Header.Set("Cookie", "antiflood="+cookie)
			}
			return nil
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("请求 %s 失败：%w", rawURL, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, nil, resp.StatusCode, fmt.Errorf("读取 %s 失败：%w", rawURL, err)
	}
	return data, resp.Request.URL, resp.StatusCode, nil
}

func pingPeGetCookie(ctx context.Context) (string, error) {
	pingPeAntifloodMu.Lock()
	v := pingPeAntiflood
	pingPeAntifloodMu.Unlock()
	if v != "" {
		return v, nil
	}
	body, _, status, err := pingPeDo(ctx, http.MethodGet, pingPeBaseURL+"/", "", nil, nil)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("请求 ping.pe 返回 HTTP %d", status)
	}
	m := pingPeAntifloodRe.FindSubmatch(body)
	if m == nil {
		return "", errors.New("ping.pe 首页未返回 antiflood 校验值")
	}
	v = string(m[1])
	pingPeAntifloodMu.Lock()
	pingPeAntiflood = v
	pingPeAntifloodMu.Unlock()
	return v, nil
}

func pingPeResetCookie() {
	pingPeAntifloodMu.Lock()
	pingPeAntiflood = ""
	pingPeAntifloodMu.Unlock()
}

func parsePingPeNodes(page []byte) map[string]pingPeNodeMeta {
	nodes := make(map[string]pingPeNodeMeta)
	for _, tag := range pingPeRowRe.FindAllSubmatch(page, -1) {
		id := string(tag[1])
		meta := pingPeNodeMeta{}
		if m := pingPeLocationRe.FindSubmatch(tag[0]); m != nil {
			meta.Location = html.UnescapeString(string(m[1]))
		}
		if m := pingPeProviderRe.FindSubmatch(tag[0]); m != nil {
			meta.Provider = html.UnescapeString(string(m[1]))
		}
		nodes[id] = meta
	}
	return nodes
}

func pingPeLoadPage(ctx context.Context, cookie, query string) (pingPePage, error) {
	pageURL := pingPeBaseURL + "/" + url.PathEscape(query) + "?browsercheck=ok"
	body, finalURL, status, err := pingPeDo(ctx, http.MethodGet, pageURL, cookie, nil, nil)
	if err != nil {
		return pingPePage{}, err
	}
	if status != http.StatusOK {
		return pingPePage{}, fmt.Errorf("打开 ping.pe 查询页返回 HTTP %d", status)
	}
	tokenMatch := pingPeTokenRe.FindSubmatch(body)
	if tokenMatch == nil {
		if strings.Contains(string(body), "Unable to validate browser") {
			return pingPePage{}, errors.New("ping.pe 浏览器校验失败")
		}
		return pingPePage{}, errors.New("ping.pe 查询页未返回任务令牌")
	}
	queryMatch := pingPeQueryRe.FindSubmatch(body)
	if queryMatch == nil {
		return pingPePage{}, errors.New("ping.pe 查询页未返回任务查询参数")
	}
	if finalURL == nil {
		return pingPePage{}, errors.New("ping.pe 查询页缺少最终地址")
	}
	return pingPePage{
		Base:     finalURL.Scheme + "://" + finalURL.Host,
		FinalURL: finalURL.String(),
		Query:    html.UnescapeString(string(queryMatch[1])),
		Token:    string(tokenMatch[1]),
		Nodes:    parsePingPeNodes(body),
	}, nil
}

func startPingPeTask(ctx context.Context, query string, ipv6 bool) (*pingPeTask, error) {
	cookie, err := pingPeGetCookie(ctx)
	if err != nil {
		return nil, err
	}
	page, err := pingPeLoadPage(ctx, cookie, query)
	if err != nil {
		pingPeResetCookie()
		cookie, err = pingPeGetCookie(ctx)
		if err != nil {
			return nil, err
		}
		page, err = pingPeLoadPage(ctx, cookie, query)
		if err != nil {
			return nil, err
		}
	}
	if len(page.Nodes) == 0 {
		return nil, errors.New("ping.pe 查询页未包含可用节点")
	}
	form := url.Values{}
	form.Set("query", page.Query)
	form.Set("interval_s", "5")
	form.Set("dense_mode", "0")
	form.Set("start_token", page.Token)
	body, _, status, err := pingPeDo(ctx, http.MethodPost, page.Base+"/ajax_startTask_v1.php", cookie, form, map[string]string{
		"Origin":           page.Base,
		"Referer":          page.FinalURL,
		"X-Requested-With": "XMLHttpRequest",
	})
	if err != nil {
		return nil, err
	}
	var resp pingPeStartResp
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("ping.pe 启动任务返回无法解析（HTTP %d）：%s", status, truncate(string(body), 200))
	}
	if !resp.OK || resp.Data.StreamID == "" {
		msg := strings.TrimSpace(resp.Error)
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", status)
		}
		return nil, fmt.Errorf("ping.pe 启动任务失败：%s", msg)
	}
	task := &pingPeTask{
		cookie:      cookie,
		base:        page.Base,
		query:       resp.UnderstoodQuery,
		command:     resp.Command,
		targetHost:  resp.Data.TargetHost,
		targetIP:    resp.Data.TargetHostResolved,
		targetPort:  resp.Data.TargetPort,
		targetType:  resp.Data.TargetType,
		nameserver:  resp.Data.TargetNameserver,
		ipv6:        resp.Data.IPv6Mode != 0 || ipv6,
		streamID:    resp.Data.StreamID,
		streamIDMTR: resp.Data.StreamIDMTR,
		nodes:       page.Nodes,
	}
	if task.query == "" {
		task.query = query
	}
	return task, nil
}

func pingPePoll(ctx context.Context, base, cookie, streamID string) (pingPePollResp, error) {
	rawURL := base + "/ajax_getPingResults_v2.php?stream_id=" + url.QueryEscape(streamID)
	body, _, status, err := pingPeDo(ctx, http.MethodGet, rawURL, cookie, nil, map[string]string{
		"X-Requested-With": "XMLHttpRequest",
	})
	if err != nil {
		return pingPePollResp{}, err
	}
	if status != http.StatusOK {
		return pingPePollResp{}, fmt.Errorf("ping.pe 轮询返回 HTTP %d：%s", status, truncate(string(body), 200))
	}
	var resp pingPePollResp
	if err := json.Unmarshal(body, &resp); err != nil {
		return pingPePollResp{}, fmt.Errorf("ping.pe 轮询返回无法解析：%w", err)
	}
	return resp, nil
}

func pingPeStop(base, cookie, streamID string) {
	if streamID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), pingPeStopTimeout)
	defer cancel()
	rawURL := base + "/ajax_stopTask.php?stream_id=" + url.QueryEscape(streamID)
	_, _, _, _ = pingPeDo(ctx, http.MethodGet, rawURL, cookie, nil, map[string]string{
		"X-Requested-With": "XMLHttpRequest",
	})
}

func pingPeSleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func parsePingPeFilter(filter string) []string {
	fields := strings.FieldsFunc(strings.ToLower(filter), func(r rune) bool {
		return r == ',' || r == '，' || r == ';' || r == '；' || unicode.IsSpace(r)
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		f = strings.TrimSpace(f)
		if f != "" {
			out = append(out, f)
		}
	}
	return out
}

func matchPingPeNode(id string, meta pingPeNodeMeta, terms []string) bool {
	if len(terms) == 0 {
		return true
	}
	haystack := strings.ToLower(id + " " + meta.Location + " " + meta.Provider)
	for _, term := range terms {
		if strings.Contains(haystack, term) {
			return true
		}
	}
	return false
}

func matchedPingPeNodeIDs(nodes map[string]pingPeNodeMeta, terms []string) []string {
	ids := make([]string, 0, len(nodes))
	for id, meta := range nodes {
		if matchPingPeNode(id, meta, terms) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

func normalizePingPeInt(v, def, min, max int) int {
	if v == 0 {
		return def
	}
	if v < min {
		return min
	}
	if v > max {
		return max
	}
	return v
}

func validatePingPeTarget(host string, allowColon bool) (string, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return "", errors.New("host 不能为空")
	}
	if len(host) > 253 {
		return "", errors.New("host 过长")
	}
	if strings.HasPrefix(host, "-") {
		return "", errors.New("host 不能以 - 开头")
	}
	for _, r := range host {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_'
		if allowColon && r == ':' {
			ok = true
		}
		if !ok {
			return "", fmt.Errorf("host 包含非法字符：%q", r)
		}
	}
	return host, nil
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func pingPeRegionOf(location string) string {
	location = strings.TrimSpace(location)
	if location == "" {
		return "Unknown"
	}
	if i := strings.Index(location, ","); i >= 0 {
		location = strings.TrimSpace(location[:i])
	}
	if location == "" {
		return "Unknown"
	}
	return location
}

func cleanPingPeHTML(raw string) string {
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = pingPeTagRe.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.Join(strings.Fields(line), " ")
		if line != "" {
			out = append(out, line)
		}
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func parsePingPeDigText(raw string) (answer string, ms float64) {
	msFound := 0.0
	msSet := false
	if m := pingPeLatencyRe.FindStringSubmatch(raw); m != nil {
		if v, err := strconv.ParseFloat(m[1], 64); err == nil {
			msFound = v
			msSet = true
		}
	}
	answer = cleanPingPeHTML(pingPeLatencyRe.ReplaceAllString(raw, ""))
	if answer == "" {
		answer = "(空结果)"
	}
	if !msSet {
		msFound = 0
	}
	return answer, msFound
}

// ==================== ping_pe ====================

type pingPePingInput struct {
	Host    string `json:"host" jsonschema:"要测试的主机名或 IP"`
	IPv6    bool   `json:"ipv6,omitempty" jsonschema:"是否强制使用 IPv6，默认 false"`
	Filter  string `json:"filter,omitempty" jsonschema:"可选，按节点 ID、地区或运营商关键词过滤，多个关键词用逗号分隔（任一匹配），不区分大小写，例如 CN,HK,Tencent"`
	Limit   int    `json:"limit,omitempty" jsonschema:"返回的节点明细上限，1 到 200，默认 30"`
	WaitSec int    `json:"wait_sec,omitempty" jsonschema:"等待各节点返回结果的最长秒数，5 到 40，默认 15"`
}

type pingPeNodeResult struct {
	NodeID   string  `json:"node_id" jsonschema:"节点 ID"`
	Location string  `json:"location,omitempty" jsonschema:"节点地区"`
	Provider string  `json:"provider,omitempty" jsonschema:"节点运营商"`
	Samples  int     `json:"samples" jsonschema:"收到的有效探测样本数（含超时）"`
	Received int     `json:"received" jsonschema:"成功收到的应答数"`
	Timeouts int     `json:"timeouts,omitempty" jsonschema:"超时次数"`
	LossPct  float64 `json:"loss_pct" jsonschema:"丢包率百分比"`
	LastMS   float64 `json:"last_ms,omitempty" jsonschema:"最近一次成功时延，毫秒"`
	AvgMS    float64 `json:"avg_ms,omitempty" jsonschema:"平均时延，毫秒"`
	BestMS   float64 `json:"best_ms,omitempty" jsonschema:"最小时延，毫秒"`
	WorstMS  float64 `json:"worst_ms,omitempty" jsonschema:"最大时延，毫秒"`
	StdevMS  float64 `json:"stdev_ms,omitempty" jsonschema:"时延标准差（抖动），毫秒"`
	Pending  bool    `json:"pending,omitempty" jsonschema:"在等待时间内未返回结果"`
}

type pingPeRegionResult struct {
	Region    string  `json:"region" jsonschema:"国家或地区（节点位置第一段）"`
	Nodes     int     `json:"nodes" jsonschema:"节点数"`
	Reachable int     `json:"reachable" jsonschema:"至少一次成功的节点数"`
	TimedOut  int     `json:"timed_out,omitempty" jsonschema:"全部超时的节点数"`
	Pending   int     `json:"pending,omitempty" jsonschema:"未返回结果的节点数"`
	AvgMS     float64 `json:"avg_ms,omitempty" jsonschema:"可达节点平均时延，毫秒"`
	MinMS     float64 `json:"min_ms,omitempty" jsonschema:"可达节点最小时延，毫秒"`
	MaxMS     float64 `json:"max_ms,omitempty" jsonschema:"可达节点最大时延，毫秒"`
}

type pingPePingOutput struct {
	Query      string               `json:"query" jsonschema:"实际执行的查询命令"`
	TargetHost string               `json:"target_host,omitempty" jsonschema:"目标主机或 IP"`
	TargetIP   string               `json:"target_ip,omitempty" jsonschema:"解析到的目标 IP"`
	IPv6       bool                 `json:"ipv6,omitempty" jsonschema:"是否使用 IPv6"`
	TotalNodes int                  `json:"total_nodes" jsonschema:"匹配的节点总数"`
	Responded  int                  `json:"responded" jsonschema:"至少收到一次应答的节点数"`
	TimedOut   int                  `json:"timed_out" jsonschema:"全部超时的节点数"`
	Pending    int                  `json:"pending,omitempty" jsonschema:"未返回结果的节点数"`
	Regions    []pingPeRegionResult `json:"regions,omitempty" jsonschema:"按地区汇总"`
	Nodes      []pingPeNodeResult   `json:"nodes" jsonschema:"节点明细，按丢包率和时延从高到低排序"`
	Truncated  bool                 `json:"truncated,omitempty" jsonschema:"节点明细是否因 limit 截断"`
}

type pingPePingSample struct {
	valid   bool
	timeout bool
	ms      float64
}

func summarizePingPePing(t *pingPeTask, matchedIDs []string, samples map[string]map[int64]pingPePingSample, limit int) pingPePingOutput {
	out := pingPePingOutput{
		Query:      t.query,
		TargetHost: t.targetHost,
		TargetIP:   t.targetIP,
		IPv6:       t.ipv6,
		TotalNodes: len(matchedIDs),
	}
	allNodes := make([]pingPeNodeResult, 0, len(matchedIDs))
	regionAcc := make(map[string]*struct {
		nodes, reachable, timedOut, pending int
		sumAvg                               float64
		minMS, maxMS                         float64
	})
	for _, id := range matchedIDs {
		meta := t.nodes[id]
		item := pingPeNodeResult{NodeID: id, Location: meta.Location, Provider: meta.Provider}
		vals := samples[id]
		if len(vals) == 0 {
			item.Pending = true
			out.Pending++
		} else {
			var sum, sumSq float64
			var valid, timeouts int
			var best, worst, lastMS float64
			var lastTS int64 = -1
			for ts, s := range vals {
				if s.valid {
					valid++
					sum += s.ms
					sumSq += s.ms * s.ms
					if best == 0 || s.ms < best {
						best = s.ms
					}
					if worst == 0 || s.ms > worst {
						worst = s.ms
					}
					if ts >= lastTS {
						lastTS = ts
						lastMS = s.ms
					}
				} else if s.timeout {
					timeouts++
				}
			}
			item.Received = valid
			item.Timeouts = timeouts
			item.Samples = valid + timeouts
			if item.Samples > 0 {
				item.LossPct = round2(float64(timeouts) / float64(item.Samples) * 100)
			}
			if valid > 0 {
				mean := sum / float64(valid)
				variance := sumSq/float64(valid) - mean*mean
				if variance < 0 {
					variance = 0
				}
				item.AvgMS = round2(mean)
				item.BestMS = round2(best)
				item.WorstMS = round2(worst)
				item.LastMS = round2(lastMS)
				item.StdevMS = round2(math.Sqrt(variance))
				out.Responded++
			} else {
				out.TimedOut++
			}
		}
		allNodes = append(allNodes, item)

		region := pingPeRegionOf(meta.Location)
		acc := regionAcc[region]
		if acc == nil {
			acc = &struct {
				nodes, reachable, timedOut, pending int
				sumAvg                               float64
				minMS, maxMS                         float64
			}{}
			regionAcc[region] = acc
		}
		acc.nodes++
		if item.Pending {
			acc.pending++
		} else if item.Received > 0 {
			acc.reachable++
			acc.sumAvg += item.AvgMS
			if acc.reachable == 1 || item.AvgMS < acc.minMS {
				acc.minMS = item.AvgMS
			}
			if acc.reachable == 1 || item.AvgMS > acc.maxMS {
				acc.maxMS = item.AvgMS
			}
		} else {
			acc.timedOut++
		}
	}

	regions := make([]pingPeRegionResult, 0, len(regionAcc))
	for name, acc := range regionAcc {
		r := pingPeRegionResult{
			Region:    name,
			Nodes:     acc.nodes,
			Reachable: acc.reachable,
			TimedOut:  acc.timedOut,
			Pending:   acc.pending,
		}
		if acc.reachable > 0 {
			r.AvgMS = round2(acc.sumAvg / float64(acc.reachable))
			r.MinMS = round2(acc.minMS)
			r.MaxMS = round2(acc.maxMS)
		}
		regions = append(regions, r)
	}
	sort.Slice(regions, func(i, j int) bool {
		if regions[i].Nodes != regions[j].Nodes {
			return regions[i].Nodes > regions[j].Nodes
		}
		return regions[i].Region < regions[j].Region
	})
	out.Regions = regions

	sort.Slice(allNodes, func(i, j int) bool {
		if allNodes[i].Pending != allNodes[j].Pending {
			return !allNodes[i].Pending
		}
		if allNodes[i].LossPct != allNodes[j].LossPct {
			return allNodes[i].LossPct > allNodes[j].LossPct
		}
		if allNodes[i].AvgMS != allNodes[j].AvgMS {
			return allNodes[i].AvgMS > allNodes[j].AvgMS
		}
		return allNodes[i].NodeID < allNodes[j].NodeID
	})
	if len(allNodes) > limit {
		out.Truncated = true
		allNodes = allNodes[:limit]
	}
	out.Nodes = allNodes
	return out
}

func lookupPingPePing(ctx context.Context, in pingPePingInput) (pingPePingOutput, error) {
	host, err := validatePingPeTarget(in.Host, true)
	if err != nil {
		return pingPePingOutput{}, err
	}
	limit := normalizePingPeInt(in.Limit, 30, 1, 200)
	waitSec := normalizePingPeInt(in.WaitSec, 15, 5, 40)
	cmd := "ping"
	if in.IPv6 {
		cmd = "ping6"
	}
	task, err := startPingPeTask(ctx, cmd+" "+host, in.IPv6)
	if err != nil {
		return pingPePingOutput{}, err
	}
	defer task.close()

	terms := parsePingPeFilter(in.Filter)
	matchedIDs := matchedPingPeNodeIDs(task.nodes, terms)
	if len(matchedIDs) == 0 {
		return pingPePingOutput{}, fmt.Errorf("没有匹配过滤条件 %q 的 ping.pe 节点", in.Filter)
	}
	matchedSet := make(map[string]bool, len(matchedIDs))
	for _, id := range matchedIDs {
		matchedSet[id] = true
	}
	samples := make(map[string]map[int64]pingPePingSample)
	deadline := time.Now().Add(time.Duration(waitSec) * time.Second)
	var lastErr error
	for {
		resp, err := pingPePoll(ctx, task.base, task.cookie, task.streamID)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				break
			}
		} else {
			lastErr = nil
			for _, item := range resp.Data {
				if !matchedSet[item.NodeID] {
					continue
				}
				var s pingPePingSample
				switch {
				case item.Result >= 0:
					s = pingPePingSample{valid: true, ms: float64(item.Result) / 1000}
				case item.Result == -2000:
					s = pingPePingSample{timeout: true}
				default:
					continue
				}
				byTS := samples[item.NodeID]
				if byTS == nil {
					byTS = make(map[int64]pingPePingSample)
					samples[item.NodeID] = byTS
				}
				byTS[item.TimestampMS] = s
			}
			allDone := true
			for _, id := range matchedIDs {
				if len(samples[id]) == 0 {
					allDone = false
					break
				}
			}
			if allDone {
				break
			}
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		d := pingPePollInterval
		if d > remaining {
			d = remaining
		}
		if !pingPeSleep(ctx, d) {
			break
		}
	}
	if len(samples) == 0 {
		if lastErr != nil {
			return pingPePingOutput{}, fmt.Errorf("ping.pe 查询失败：%w", lastErr)
		}
		if ctx.Err() != nil {
			return pingPePingOutput{}, fmt.Errorf("ping.pe 查询被取消：%w", ctx.Err())
		}
		return pingPePingOutput{}, fmt.Errorf("ping.pe 在 %d 秒内未返回任何 Ping 结果", waitSec)
	}
	return summarizePingPePing(task, matchedIDs, samples, limit), nil
}

func formatPingPePing(out pingPePingOutput) string {
	target := out.TargetHost
	if out.TargetIP != "" && out.TargetIP != out.TargetHost {
		target += " (" + out.TargetIP + ")"
	}
	head := fmt.Sprintf("ping.pe 全球 Ping %s：%d 个节点中 %d 个可达，%d 个超时", target, out.TotalNodes, out.Responded, out.TimedOut)
	if out.Pending > 0 {
		head += fmt.Sprintf("，%d 个未返回", out.Pending)
	}
	var b strings.Builder
	b.WriteString(head)
	if len(out.Regions) > 0 {
		b.WriteString("\n地区汇总：")
		parts := make([]string, 0, len(out.Regions))
		for _, r := range out.Regions {
			s := fmt.Sprintf("%s %d节点/可达%d", r.Region, r.Nodes, r.Reachable)
			if r.Reachable > 0 {
				s += fmt.Sprintf("/均%.2fms/范围%.2f-%.2fms", r.AvgMS, r.MinMS, r.MaxMS)
			}
			if r.TimedOut > 0 {
				s += fmt.Sprintf("/超时%d", r.TimedOut)
			}
			if r.Pending > 0 {
				s += fmt.Sprintf("/未返回%d", r.Pending)
			}
			parts = append(parts, s)
		}
		b.WriteString(strings.Join(parts, "；"))
	}
	if len(out.Nodes) > 0 {
		b.WriteString("\n节点明细：")
		for _, n := range out.Nodes {
			region := strings.TrimSpace(n.Location)
			if region == "" {
				region = n.NodeID
			} else if n.Provider != "" {
				region += " · " + n.Provider
			}
			if n.Pending {
				b.WriteString(fmt.Sprintf("\n- %s [%s]：等待超时前未返回", region, n.NodeID))
				continue
			}
			line := fmt.Sprintf("\n- %s [%s]：丢包 %.1f%%", region, n.NodeID, n.LossPct)
			if n.Received > 0 {
				line += fmt.Sprintf("，平均 %.2f ms（最好 %.2f / 最差 %.2f）", n.AvgMS, n.BestMS, n.WorstMS)
			} else {
				line += "，全部超时"
			}
			b.WriteString(line)
		}
		if out.Truncated {
			b.WriteString("\n（节点明细已按 limit 截断，可调整 filter 或 limit 查看更多）")
		}
	}
	return b.String()
}

func pingPePingTool(ctx context.Context, _ *mcp.CallToolRequest, in pingPePingInput) (*mcp.CallToolResult, pingPePingOutput, error) {
	out, err := lookupPingPePing(ctx, in)
	if err != nil {
		return nil, pingPePingOutput{}, err
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: formatPingPePing(out)}},
	}, out, nil
}

// ==================== tcp_pe ====================

type pingPeTCPInput struct {
	Host    string `json:"host" jsonschema:"目标主机名或 IP"`
	Port    int    `json:"port,omitempty" jsonschema:"目标端口，1 到 65535，默认 80"`
	IPv6    bool   `json:"ipv6,omitempty" jsonschema:"是否强制使用 IPv6，默认 false"`
	Filter  string `json:"filter,omitempty" jsonschema:"可选，按节点 ID、地区或运营商关键词过滤，多个关键词用逗号分隔（任一匹配）"`
	Limit   int    `json:"limit,omitempty" jsonschema:"返回的节点明细上限，1 到 200，默认 50"`
	WaitSec int    `json:"wait_sec,omitempty" jsonschema:"等待各节点返回结果的最长秒数，5 到 40，默认 15"`
}

type pingPeTCPNode struct {
	NodeID    string  `json:"node_id" jsonschema:"节点 ID"`
	Location  string  `json:"location,omitempty" jsonschema:"节点地区"`
	Provider  string  `json:"provider,omitempty" jsonschema:"节点运营商"`
	Status    string  `json:"status" jsonschema:"success、failed 或 pending"`
	LatencyMS float64 `json:"latency_ms,omitempty" jsonschema:"TCP 建连时延，毫秒"`
}

type pingPeTCPOutput struct {
	Query      string          `json:"query" jsonschema:"实际执行的查询命令"`
	TargetHost string          `json:"target_host,omitempty" jsonschema:"目标主机"`
	TargetIP   string          `json:"target_ip,omitempty" jsonschema:"解析到的目标 IP"`
	TargetPort int             `json:"target_port,omitempty" jsonschema:"目标端口"`
	IPv6       bool            `json:"ipv6,omitempty" jsonschema:"是否使用 IPv6"`
	TotalNodes int             `json:"total_nodes" jsonschema:"匹配的节点总数"`
	Success    int             `json:"success" jsonschema:"连接成功的节点数"`
	Failed     int             `json:"failed" jsonschema:"连接失败的节点数"`
	Pending    int             `json:"pending,omitempty" jsonschema:"未返回结果的节点数"`
	Nodes      []pingPeTCPNode `json:"nodes" jsonschema:"节点明细，失败节点排前"`
	Truncated  bool            `json:"truncated,omitempty" jsonschema:"节点明细是否因 limit 截断"`
}

type pingPeTCPSample struct {
	status  string
	latency float64
	ts      int64
}

func lookupPingPeTCP(ctx context.Context, in pingPeTCPInput) (pingPeTCPOutput, error) {
	host, err := validatePingPeTarget(in.Host, true)
	if err != nil {
		return pingPeTCPOutput{}, err
	}
	port := in.Port
	if port == 0 {
		port = 80
	}
	if port < 1 || port > 65535 {
		return pingPeTCPOutput{}, errors.New("port 必须在 1 到 65535 之间")
	}
	limit := normalizePingPeInt(in.Limit, 50, 1, 200)
	waitSec := normalizePingPeInt(in.WaitSec, 15, 5, 40)
	cmd := "tcp"
	if in.IPv6 {
		cmd = "tcp6"
	}
	hostPort := net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(port))
	if !strings.Contains(host, ":") {
		hostPort = host + ":" + strconv.Itoa(port)
	}
	task, err := startPingPeTask(ctx, cmd+" "+hostPort, in.IPv6)
	if err != nil {
		return pingPeTCPOutput{}, err
	}
	defer task.close()
	if task.targetPort == 0 {
		task.targetPort = port
	}

	terms := parsePingPeFilter(in.Filter)
	matchedIDs := matchedPingPeNodeIDs(task.nodes, terms)
	if len(matchedIDs) == 0 {
		return pingPeTCPOutput{}, fmt.Errorf("没有匹配过滤条件 %q 的 ping.pe 节点", in.Filter)
	}
	matchedSet := make(map[string]bool, len(matchedIDs))
	for _, id := range matchedIDs {
		matchedSet[id] = true
	}
	results := make(map[string]pingPeTCPSample)
	deadline := time.Now().Add(time.Duration(waitSec) * time.Second)
	var lastErr error
	for {
		resp, err := pingPePoll(ctx, task.base, task.cookie, task.streamID)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				break
			}
		} else {
			lastErr = nil
			for _, item := range resp.Data {
				if !matchedSet[item.NodeID] {
					continue
				}
				var sample pingPeTCPSample
				switch {
				case item.Result == 0:
					sample = pingPeTCPSample{status: "success", ts: item.TimestampMS}
				case item.Result == 1:
					sample = pingPeTCPSample{status: "failed", ts: item.TimestampMS}
				case item.Result > 1:
					sample = pingPeTCPSample{status: "success", latency: float64(item.Result) / 1000, ts: item.TimestampMS}
				default:
					continue
				}
				if cur, ok := results[item.NodeID]; !ok || sample.ts >= cur.ts {
					results[item.NodeID] = sample
				}
			}
			allDone := true
			for _, id := range matchedIDs {
				if _, ok := results[id]; !ok {
					allDone = false
					break
				}
			}
			if allDone {
				break
			}
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		d := pingPePollInterval
		if d > remaining {
			d = remaining
		}
		if !pingPeSleep(ctx, d) {
			break
		}
	}
	if len(results) == 0 && len(matchedIDs) > 0 {
		if lastErr != nil {
			return pingPeTCPOutput{}, fmt.Errorf("ping.pe 查询失败：%w", lastErr)
		}
		if ctx.Err() != nil {
			return pingPeTCPOutput{}, fmt.Errorf("ping.pe 查询被取消：%w", ctx.Err())
		}
		return pingPeTCPOutput{}, fmt.Errorf("ping.pe 在 %d 秒内未返回任何 TCP 结果", waitSec)
	}

	out := pingPeTCPOutput{
		Query:      task.query,
		TargetHost: task.targetHost,
		TargetIP:   task.targetIP,
		TargetPort: task.targetPort,
		IPv6:       task.ipv6,
		TotalNodes: len(matchedIDs),
	}
	nodes := make([]pingPeTCPNode, 0, len(matchedIDs))
	for _, id := range matchedIDs {
		meta := task.nodes[id]
		n := pingPeTCPNode{NodeID: id, Location: meta.Location, Provider: meta.Provider, Status: "pending"}
		if s, ok := results[id]; ok {
			n.Status = s.status
			n.LatencyMS = round2(s.latency)
			if s.status == "success" {
				out.Success++
			} else {
				out.Failed++
			}
		} else {
			out.Pending++
		}
		nodes = append(nodes, n)
	}
	rank := func(s string) int {
		switch s {
		case "failed":
			return 0
		case "success":
			return 1
		default:
			return 2
		}
	}
	sort.Slice(nodes, func(i, j int) bool {
		ri, rj := rank(nodes[i].Status), rank(nodes[j].Status)
		if ri != rj {
			return ri < rj
		}
		if nodes[i].LatencyMS != nodes[j].LatencyMS {
			return nodes[i].LatencyMS > nodes[j].LatencyMS
		}
		return nodes[i].NodeID < nodes[j].NodeID
	})
	if len(nodes) > limit {
		out.Truncated = true
		nodes = nodes[:limit]
	}
	out.Nodes = nodes
	return out, nil
}

func formatPingPeTCP(out pingPeTCPOutput) string {
	host := out.TargetHost
	if out.TargetIP != "" && out.TargetIP != out.TargetHost {
		host += " (" + out.TargetIP + ")"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "ping.pe 全球 TCP %s:%d：%d 个节点中 %d 个成功，%d 个失败", host, out.TargetPort, out.TotalNodes, out.Success, out.Failed)
	if out.Pending > 0 {
		fmt.Fprintf(&b, "，%d 个未返回", out.Pending)
	}
	if len(out.Nodes) > 0 {
		b.WriteString("\n节点明细：")
		for _, n := range out.Nodes {
			region := strings.TrimSpace(n.Location)
			if region == "" {
				region = n.NodeID
			} else if n.Provider != "" {
				region += " · " + n.Provider
			}
			switch n.Status {
			case "success":
				if n.LatencyMS > 0 {
					fmt.Fprintf(&b, "\n- %s [%s]：成功，%.2f ms", region, n.NodeID, n.LatencyMS)
				} else {
					fmt.Fprintf(&b, "\n- %s [%s]：成功", region, n.NodeID)
				}
			case "failed":
				fmt.Fprintf(&b, "\n- %s [%s]：连接失败", region, n.NodeID)
			default:
				fmt.Fprintf(&b, "\n- %s [%s]：等待超时前未返回", region, n.NodeID)
			}
		}
		if out.Truncated {
			b.WriteString("\n（节点明细已按 limit 截断，可调整 filter 或 limit 查看更多）")
		}
	}
	return b.String()
}

func pingPeTCPTool(ctx context.Context, _ *mcp.CallToolRequest, in pingPeTCPInput) (*mcp.CallToolResult, pingPeTCPOutput, error) {
	out, err := lookupPingPeTCP(ctx, in)
	if err != nil {
		return nil, pingPeTCPOutput{}, err
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: formatPingPeTCP(out)}},
	}, out, nil
}

// ==================== dig_pe ====================

type pingPeDNSInput struct {
	Host       string `json:"host" jsonschema:"要解析的域名或地址"`
	RecordType string `json:"record_type,omitempty" jsonschema:"记录类型：A、AAAA、CNAME、TXT、MX、NS、PTR、CAA、SOA，默认 A"`
	Nameserver string `json:"nameserver,omitempty" jsonschema:"可选，指定 DNS 服务器（IPv4 地址），默认 8.8.8.8"`
	Filter     string `json:"filter,omitempty" jsonschema:"可选，按节点 ID、地区或运营商关键词过滤，多个关键词用逗号分隔（任一匹配）"`
	Limit      int    `json:"limit,omitempty" jsonschema:"返回的不同解析结果上限，1 到 100，默认 20"`
	WaitSec    int    `json:"wait_sec,omitempty" jsonschema:"等待各节点返回结果的最长秒数，5 到 40，默认 12"`
}

type pingPeDNSAnswer struct {
	Answer   string   `json:"answer" jsonschema:"解析结果文本"`
	Nodes    int      `json:"nodes" jsonschema:"返回该结果的节点数"`
	AvgMS    float64  `json:"avg_ms,omitempty" jsonschema:"平均响应时延，毫秒"`
	Examples []string `json:"examples,omitempty" jsonschema:"示例节点（地区 · 运营商）"`
}

type pingPeDNSOutput struct {
	Query        string            `json:"query" jsonschema:"实际执行的查询命令"`
	TargetHost   string            `json:"target_host,omitempty" jsonschema:"解析的域名或地址"`
	RecordType   string            `json:"record_type,omitempty" jsonschema:"记录类型"`
	Nameserver   string            `json:"nameserver,omitempty" jsonschema:"使用的 DNS 服务器"`
	TotalNodes   int               `json:"total_nodes" jsonschema:"匹配的节点总数"`
	Answered     int               `json:"answered" jsonschema:"返回解析结果的节点数"`
	Pending      int               `json:"pending,omitempty" jsonschema:"未返回结果的节点数"`
	AnswerGroups int               `json:"answer_groups" jsonschema:"不同解析结果的数量"`
	Answers      []pingPeDNSAnswer `json:"answers" jsonschema:"不同解析结果及出现次数"`
	Truncated    bool              `json:"truncated,omitempty" jsonschema:"解析结果列表是否因 limit 截断"`
}

var pingPeDNSRecordTypes = map[string]bool{
	"A": true, "AAAA": true, "CNAME": true, "TXT": true, "MX": true,
	"NS": true, "PTR": true, "CAA": true, "SOA": true,
}

type pingPeDNSNodeAnswer struct {
	answer string
	ms     float64
	ts     int64
}

func lookupPingPeDNS(ctx context.Context, in pingPeDNSInput) (pingPeDNSOutput, error) {
	host := strings.ToLower(strings.TrimSpace(in.Host))
	if host == "" {
		return pingPeDNSOutput{}, errors.New("host 不能为空")
	}
	if len(host) > 253 {
		return pingPeDNSOutput{}, errors.New("host 过长")
	}
	for _, r := range host {
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_'
		if !ok {
			return pingPeDNSOutput{}, fmt.Errorf("host 包含非法字符：%q", r)
		}
	}
	recordType := strings.ToUpper(strings.TrimSpace(in.RecordType))
	if recordType == "" {
		recordType = "A"
	}
	if !pingPeDNSRecordTypes[recordType] {
		return pingPeDNSOutput{}, fmt.Errorf("不支持的 record_type：%s", in.RecordType)
	}
	nameserver := strings.TrimSpace(in.Nameserver)
	if nameserver != "" {
		ip := net.ParseIP(nameserver)
		if ip == nil || ip.To4() == nil {
			return pingPeDNSOutput{}, errors.New("nameserver 必须是合法的 IPv4 地址")
		}
	}
	limit := normalizePingPeInt(in.Limit, 20, 1, 100)
	waitSec := normalizePingPeInt(in.WaitSec, 12, 5, 40)
	query := "dig " + host + ":" + recordType
	if nameserver != "" {
		query += ":" + nameserver
	}
	task, err := startPingPeTask(ctx, query, false)
	if err != nil {
		return pingPeDNSOutput{}, err
	}
	defer task.close()

	terms := parsePingPeFilter(in.Filter)
	matchedIDs := matchedPingPeNodeIDs(task.nodes, terms)
	if len(matchedIDs) == 0 {
		return pingPeDNSOutput{}, fmt.Errorf("没有匹配过滤条件 %q 的 ping.pe 节点", in.Filter)
	}
	matchedSet := make(map[string]bool, len(matchedIDs))
	for _, id := range matchedIDs {
		matchedSet[id] = true
	}
	nodeAnswers := make(map[string]pingPeDNSNodeAnswer)
	deadline := time.Now().Add(time.Duration(waitSec) * time.Second)
	var lastErr error
	for {
		resp, err := pingPePoll(ctx, task.base, task.cookie, task.streamID)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				break
			}
		} else {
			lastErr = nil
			for _, item := range resp.Data {
				if !matchedSet[item.NodeID] || strings.TrimSpace(item.ResultText) == "" {
					continue
				}
				answer, ms := parsePingPeDigText(item.ResultText)
				if cur, ok := nodeAnswers[item.NodeID]; !ok || item.TimestampMS >= cur.ts {
					nodeAnswers[item.NodeID] = pingPeDNSNodeAnswer{answer: answer, ms: ms, ts: item.TimestampMS}
				}
			}
			allDone := true
			for _, id := range matchedIDs {
				if _, ok := nodeAnswers[id]; !ok {
					allDone = false
					break
				}
			}
			if allDone {
				break
			}
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		d := pingPePollInterval
		if d > remaining {
			d = remaining
		}
		if !pingPeSleep(ctx, d) {
			break
		}
	}
	if len(nodeAnswers) == 0 {
		if lastErr != nil {
			return pingPeDNSOutput{}, fmt.Errorf("ping.pe 查询失败：%w", lastErr)
		}
		if ctx.Err() != nil {
			return pingPeDNSOutput{}, fmt.Errorf("ping.pe 查询被取消：%w", ctx.Err())
		}
		return pingPeDNSOutput{}, fmt.Errorf("ping.pe 在 %d 秒内未返回任何 DNS 结果", waitSec)
	}

	type answerAcc struct {
		nodes    int
		sumMS    float64
		countMS  int
		examples []string
		seen     map[string]bool
	}
	groups := make(map[string]*answerAcc)
	for _, id := range matchedIDs {
		na, ok := nodeAnswers[id]
		if !ok {
			continue
		}
		acc := groups[na.answer]
		if acc == nil {
			acc = &answerAcc{seen: make(map[string]bool)}
			groups[na.answer] = acc
		}
		acc.nodes++
		if na.ms > 0 {
			acc.sumMS += na.ms
			acc.countMS++
		}
		meta := task.nodes[id]
		label := strings.TrimSpace(meta.Location)
		if meta.Provider != "" {
			if label != "" {
				label += " · " + meta.Provider
			} else {
				label = meta.Provider
			}
		}
		if label == "" {
			label = id
		}
		if !acc.seen[label] && len(acc.examples) < 3 {
			acc.seen[label] = true
			acc.examples = append(acc.examples, label)
		}
	}
	allAnswers := make([]pingPeDNSAnswer, 0, len(groups))
	for answer, acc := range groups {
		a := pingPeDNSAnswer{Answer: answer, Nodes: acc.nodes, Examples: acc.examples}
		if acc.countMS > 0 {
			a.AvgMS = round2(acc.sumMS / float64(acc.countMS))
		}
		allAnswers = append(allAnswers, a)
	}
	sort.Slice(allAnswers, func(i, j int) bool {
		if allAnswers[i].Nodes != allAnswers[j].Nodes {
			return allAnswers[i].Nodes > allAnswers[j].Nodes
		}
		return allAnswers[i].Answer < allAnswers[j].Answer
	})

	ns := task.nameserver
	if ns == "" {
		ns = nameserver
	}
	if ns == "" {
		ns = "8.8.8.8"
	}
	rt := task.targetType
	if rt == "" {
		rt = recordType
	}
	out := pingPeDNSOutput{
		Query:        task.query,
		TargetHost:   host,
		RecordType:   rt,
		Nameserver:   ns,
		TotalNodes:   len(matchedIDs),
		Answered:     len(nodeAnswers),
		Pending:      len(matchedIDs) - len(nodeAnswers),
		AnswerGroups: len(allAnswers),
	}
	if len(allAnswers) > limit {
		out.Truncated = true
		allAnswers = allAnswers[:limit]
	}
	out.Answers = allAnswers
	return out, nil
}

func formatPingPeDNS(out pingPeDNSOutput) string {
	var b strings.Builder
	fmt.Fprintf(&b, "ping.pe 全球 DNS %s %s @ %s：%d/%d 个节点返回结果，共 %d 种不同解析", out.TargetHost, out.RecordType, out.Nameserver, out.Answered, out.TotalNodes, out.AnswerGroups)
	for _, a := range out.Answers {
		line := fmt.Sprintf("\n- [%d 个节点] %s", a.Nodes, a.Answer)
		if a.AvgMS > 0 {
			line += fmt.Sprintf("（平均 %.2f ms）", a.AvgMS)
		}
		if len(a.Examples) > 0 {
			line += "，例如 " + strings.Join(a.Examples, "、")
		}
		b.WriteString(line)
	}
	if out.Truncated {
		b.WriteString("\n（解析结果已按 limit 截断，可调整 limit 查看更多）")
	}
	return b.String()
}

func pingPeDNSTool(ctx context.Context, _ *mcp.CallToolRequest, in pingPeDNSInput) (*mcp.CallToolResult, pingPeDNSOutput, error) {
	out, err := lookupPingPeDNS(ctx, in)
	if err != nil {
		return nil, pingPeDNSOutput{}, err
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: formatPingPeDNS(out)}},
	}, out, nil
}

// ==================== mtr_pe ====================

type pingPeMTRInput struct {
	Host    string `json:"host" jsonschema:"目标主机名或 IP"`
	IPv6    bool   `json:"ipv6,omitempty" jsonschema:"是否强制使用 IPv6，默认 false"`
	Filter  string `json:"filter,omitempty" jsonschema:"可选，按节点 ID、地区或运营商关键词过滤（任一匹配），建议指定地区以缩小范围，如 CN,HK"`
	Limit   int    `json:"limit,omitempty" jsonschema:"返回的节点报告上限，1 到 20，默认 5"`
	WaitSec int    `json:"wait_sec,omitempty" jsonschema:"等待节点返回 MTR 的最长秒数，5 到 45，默认 30"`
}

type pingPeMTRNode struct {
	NodeID   string `json:"node_id" jsonschema:"节点 ID"`
	Location string `json:"location,omitempty" jsonschema:"节点地区"`
	Provider string `json:"provider,omitempty" jsonschema:"节点运营商"`
	Report   string `json:"report" jsonschema:"MTR 路由追踪报告文本"`
}

type pingPeMTROutput struct {
	Query      string          `json:"query" jsonschema:"实际执行的查询命令"`
	TargetHost string          `json:"target_host,omitempty" jsonschema:"目标主机或 IP"`
	TargetIP   string          `json:"target_ip,omitempty" jsonschema:"解析到的目标 IP"`
	IPv6       bool            `json:"ipv6,omitempty" jsonschema:"是否使用 IPv6"`
	TotalNodes int             `json:"total_nodes" jsonschema:"匹配的节点总数"`
	Returned   int             `json:"returned" jsonschema:"返回报告的节点数"`
	Pending    int             `json:"pending,omitempty" jsonschema:"未返回报告的节点数"`
	Nodes      []pingPeMTRNode `json:"nodes" jsonschema:"节点 MTR 报告"`
	Truncated  bool            `json:"truncated,omitempty" jsonschema:"报告列表是否因 limit 截断"`
}

func lookupPingPeMTR(ctx context.Context, in pingPeMTRInput) (pingPeMTROutput, error) {
	host, err := validatePingPeTarget(in.Host, true)
	if err != nil {
		return pingPeMTROutput{}, err
	}
	limit := normalizePingPeInt(in.Limit, 5, 1, 20)
	waitSec := normalizePingPeInt(in.WaitSec, 30, 5, 45)
	cmd := "mtr"
	if in.IPv6 {
		cmd = "mtr6"
	}
	task, err := startPingPeTask(ctx, cmd+" "+host, in.IPv6)
	if err != nil {
		return pingPeMTROutput{}, err
	}
	defer task.close()

	terms := parsePingPeFilter(in.Filter)
	matchedIDs := matchedPingPeNodeIDs(task.nodes, terms)
	if len(matchedIDs) == 0 {
		return pingPeMTROutput{}, fmt.Errorf("没有匹配过滤条件 %q 的 ping.pe 节点", in.Filter)
	}
	matchedSet := make(map[string]bool, len(matchedIDs))
	for _, id := range matchedIDs {
		matchedSet[id] = true
	}
	reports := make(map[string]string)
	deadline := time.Now().Add(time.Duration(waitSec) * time.Second)
	var lastErr error
	for {
		resp, err := pingPePoll(ctx, task.base, task.cookie, task.streamID)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				break
			}
		} else {
			lastErr = nil
			for _, item := range resp.Data {
				if !matchedSet[item.NodeID] || strings.TrimSpace(item.ResultText) == "" {
					continue
				}
				report := cleanPingPeHTML(item.ResultText)
				if report != "" {
					reports[item.NodeID] = report
				}
			}
			if len(reports) >= limit {
				break
			}
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		d := pingPePollInterval
		if d > remaining {
			d = remaining
		}
		if !pingPeSleep(ctx, d) {
			break
		}
	}
	if len(reports) == 0 {
		if lastErr != nil {
			return pingPeMTROutput{}, fmt.Errorf("ping.pe 查询失败：%w", lastErr)
		}
		if ctx.Err() != nil {
			return pingPeMTROutput{}, fmt.Errorf("ping.pe 查询被取消：%w", ctx.Err())
		}
		return pingPeMTROutput{}, fmt.Errorf("ping.pe 在 %d 秒内未返回 MTR 结果，可增大 wait_sec 或使用 filter 指定节点", waitSec)
	}
	ids := make([]string, 0, len(reports))
	for id := range reports {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if len(ids) > limit {
		ids = ids[:limit]
	}
	nodes := make([]pingPeMTRNode, 0, len(ids))
	for _, id := range ids {
		meta := task.nodes[id]
		nodes = append(nodes, pingPeMTRNode{
			NodeID:   id,
			Location: meta.Location,
			Provider: meta.Provider,
			Report:   truncate(reports[id], 4000),
		})
	}
	return pingPeMTROutput{
		Query:      task.query,
		TargetHost: task.targetHost,
		TargetIP:   task.targetIP,
		IPv6:       task.ipv6,
		TotalNodes: len(matchedIDs),
		Returned:   len(nodes),
		Pending:    len(matchedIDs) - len(nodes),
		Nodes:      nodes,
		Truncated:  len(reports) >= limit && len(matchedIDs) > len(nodes),
	}, nil
}

func formatPingPeMTR(out pingPeMTROutput) string {
	target := out.TargetHost
	if out.TargetIP != "" && out.TargetIP != out.TargetHost {
		target += " (" + out.TargetIP + ")"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "ping.pe 全球 MTR %s：匹配 %d 个节点，返回 %d 份报告", target, out.TotalNodes, out.Returned)
	for _, n := range out.Nodes {
		region := strings.TrimSpace(n.Location)
		if region == "" {
			region = n.NodeID
		} else if n.Provider != "" {
			region += " · " + n.Provider
		}
		fmt.Fprintf(&b, "\n\n[%s] %s\n%s", n.NodeID, region, n.Report)
	}
	if out.Truncated {
		b.WriteString("\n\n（报告列表已按 limit 截断，可调整 filter 或 limit 查看更多）")
	}
	return b.String()
}

func pingPeMTRTool(ctx context.Context, _ *mcp.CallToolRequest, in pingPeMTRInput) (*mcp.CallToolResult, pingPeMTROutput, error) {
	out, err := lookupPingPeMTR(ctx, in)
	if err != nil {
		return nil, pingPeMTROutput{}, err
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: formatPingPeMTR(out)}},
	}, out, nil
}
