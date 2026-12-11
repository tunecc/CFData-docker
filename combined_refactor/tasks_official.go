package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const defaultOfficialStopCount = 20

type officialScanFunc func(ctx context.Context, ip string, port int, delay int) (*ScanResult, string, string)

const (
	maxOfficialDCQuotaRows  = 64
	maxOfficialDCQuotaCount = 100000
)

// officialDCQuota 表示官方优选模式下单个数据中心的合格 IP 配额。
type officialDCQuota struct {
	DC    string `json:"dc"`
	Count int    `json:"count"`
}

func normalizeOfficialTargetDC(value string) string {
	return strings.ToUpper(strings.TrimSpace(value))
}

func resolveOfficialStopCount(value *int) int {
	if value == nil {
		return defaultOfficialStopCount
	}
	if *value < 0 {
		return defaultOfficialStopCount
	}
	return *value
}

// normalizeOfficialDCQuotas 去除空 DC、统一大写并丢弃重复项（保留首次出现），用于运行时消费。
func normalizeOfficialDCQuotas(quotas []officialDCQuota) []officialDCQuota {
	if len(quotas) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(quotas))
	out := make([]officialDCQuota, 0, len(quotas))
	for _, quota := range quotas {
		dc := normalizeOfficialTargetDC(quota.DC)
		if dc == "" || seen[dc] {
			continue
		}
		seen[dc] = true
		count := quota.Count
		if count < 0 {
			count = 0
		}
		out = append(out, officialDCQuota{DC: dc, Count: count})
	}
	return out
}

func validateOfficialDCQuotas(quotas []officialDCQuota) error {
	if len(quotas) > maxOfficialDCQuotaRows {
		return fmt.Errorf("数据中心配额最多 %d 行", maxOfficialDCQuotaRows)
	}
	seen := make(map[string]bool, len(quotas))
	for _, quota := range quotas {
		dc := normalizeOfficialTargetDC(quota.DC)
		if dc == "" {
			return fmt.Errorf("数据中心代码不能为空")
		}
		if quota.Count < 1 || quota.Count > maxOfficialDCQuotaCount {
			return fmt.Errorf("数据中心 %s 的合格 IP 条数必须在 1-%d 之间", dc, maxOfficialDCQuotaCount)
		}
		if seen[dc] {
			return fmt.Errorf("数据中心 %s 重复配置", dc)
		}
		seen[dc] = true
	}
	return nil
}

func formatOfficialQuotaSummary(quotas []officialDCQuota) string {
	parts := make([]string, 0, len(quotas))
	for _, quota := range quotas {
		parts = append(parts, fmt.Sprintf("%s=%d", quota.DC, quota.Count))
	}
	return strings.Join(parts, "、")
}

func officialQuotaCounts(quotas []officialDCQuota) map[string]int {
	counts := make(map[string]int, len(quotas))
	for _, quota := range quotas {
		counts[normalizeOfficialTargetDC(quota.DC)] = quota.Count
	}
	return counts
}

func officialQuotaDCs(quotas []officialDCQuota) []string {
	dcs := make([]string, 0, len(quotas))
	for _, quota := range quotas {
		dcs = append(dcs, quota.DC)
	}
	return dcs
}

// officialQuotaLibraryIPs 返回所有配置 DC 在数据中心库中的 IP 并集。
// 任一 DC 在库中缺失或没有 IP 时返回 false，调用方回退到全量候选池。
func officialQuotaLibraryIPs(ipType int, quotas []officialDCQuota) ([]string, bool) {
	if len(quotas) == 0 {
		return nil, false
	}
	seen := make(map[string]bool)
	var out []string
	for _, quota := range quotas {
		ips := libraryIPsForDC(ipType, quota.DC)
		if len(ips) == 0 {
			return nil, false
		}
		for _, ip := range ips {
			if seen[ip] {
				continue
			}
			seen[ip] = true
			out = append(out, ip)
		}
	}
	return out, true
}

func scanOfficialIP(ctx context.Context, ip string, port int, delay int) (*ScanResult, string, string) {
	dialer := &net.Dialer{Timeout: timeout}
	start := time.Now()
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(ip, strconv.Itoa(port)))
	if err != nil {
		return nil, "tcp_connect_failed", err.Error()
	}

	if delay > 0 && time.Since(start).Milliseconds() > int64(delay) {
		conn.Close()
		return nil, "delay_exceeded", fmt.Sprintf("connect=%dms, delay=%dms", time.Since(start).Milliseconds(), delay)
	}

	connClosed := false
	closeConn := func() {
		if !connClosed {
			connClosed = true
			conn.Close()
		}
	}
	defer closeConn()

	tcpDuration := time.Since(start)
	scheme := "http://"
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return conn, nil
		},
	}
	if isTLSPort(port) {
		scheme = "https://"
		transport.TLSClientConfig = tlsConfigWithRootCAs("speed.cloudflare.com")
	}

	client := http.Client{
		Transport: wrapDebugTransport("official-trace", transport),
		Timeout:   3 * time.Second,
	}

	req, err := http.NewRequestWithContext(ctx, "GET", scheme+requestURL, nil)
	if err != nil {
		return nil, "request_create_failed", err.Error()
	}
	req.Host = "speed.cloudflare.com"
	req.Header.Set("User-Agent", "Mozilla/5.0")
	req.Close = true

	resp, err := client.Do(req)
	if err != nil {
		return nil, "trace_request_failed", err.Error()
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	if err != nil {
		return nil, "trace_read_failed", err.Error()
	}
	bodyStr := string(bodyBytes)
	trace := parseTraceResponse(bodyStr)
	dataCenter := strings.TrimSpace(trace["colo"])
	if dataCenter == "" {
		if debugMode {
			sendLog(fmt.Sprintf("[official-scan-debug] trace missing colo: ip=%s port=%d body=%q", ip, port, strings.TrimSpace(bodyStr)))
		}
		return nil, "trace_missing_colo", strings.TrimSpace(bodyStr)
	}

	loc := locationMap[dataCenter]
	res := &ScanResult{
		IP:          ip,
		Port:        port,
		DataCenter:  dataCenter,
		DCCountry:   loc.Cca2,
		Region:      loc.Region,
		City:        loc.City,
		LatencyStr:  fmt.Sprintf("%dms", tcpDuration.Milliseconds()),
		TCPDuration: tcpDuration,
	}
	return res, "", ""
}

func scanOfficialHTTP(ctx context.Context, ip string, port int, delay int) (*ScanResult, string, string) {
	mul := latencyMultiplier(scanModeHTTPing, isTLSPort(port))
	effectiveDelay := int(float64(delay) * mul)

	dialer := &net.Dialer{Timeout: timeout}
	start := time.Now()
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(ip, strconv.Itoa(port)))
	if err != nil {
		return nil, "tcp_connect_failed", err.Error()
	}
	if delay > 0 {
		if time.Since(start).Milliseconds() > int64(effectiveDelay) {
			conn.Close()
			return nil, "delay_exceeded", fmt.Sprintf("connect=%dms, effective_delay=%dms", time.Since(start).Milliseconds(), effectiveDelay)
		}
	}

	connClosed := false
	closeConn := func() {
		if !connClosed {
			connClosed = true
			conn.Close()
		}
	}
	defer closeConn()

	scheme := "http://"
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return conn, nil
		},
	}
	if isTLSPort(port) {
		scheme = "https://"
		transport.TLSClientConfig = tlsConfigWithRootCAs("speed.cloudflare.com")
	}

	client := http.Client{
		Transport: wrapDebugTransport("official-httping", transport),
		Timeout:   3 * time.Second,
	}

	reqStart := time.Now()
	req, err := http.NewRequestWithContext(ctx, "GET", scheme+requestURL, nil)
	if err != nil {
		return nil, "request_create_failed", err.Error()
	}
	req.Host = "speed.cloudflare.com"
	req.Header.Set("User-Agent", "Mozilla/5.0")
	req.Close = true

	resp, err := client.Do(req)
	if err != nil {
		return nil, "http_get_failed", err.Error()
	}
	reqDuration := time.Since(reqStart)

	if delay > 0 && reqDuration.Milliseconds() > int64(effectiveDelay) {
		resp.Body.Close()
		return nil, "delay_exceeded", fmt.Sprintf("ttfb=%dms, effective_delay=%dms", reqDuration.Milliseconds(), effectiveDelay)
	}

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	if err != nil {
		return nil, "trace_read_failed", err.Error()
	}
	bodyStr := string(bodyBytes)
	trace := parseTraceResponse(bodyStr)
	dataCenter := strings.TrimSpace(trace["colo"])
	if dataCenter == "" {
		if debugMode {
			sendLog(fmt.Sprintf("[official-httping-debug] trace missing colo: ip=%s port=%d body=%q", ip, port, strings.TrimSpace(bodyStr)))
		}
		return nil, "trace_missing_colo", strings.TrimSpace(bodyStr)
	}

	loc := locationMap[dataCenter]
	res := &ScanResult{
		IP:          ip,
		Port:        port,
		DataCenter:  dataCenter,
		DCCountry:   loc.Cca2,
		Region:      loc.Region,
		City:        loc.City,
		LatencyStr:  fmt.Sprintf("%dms", reqDuration.Milliseconds()),
		TCPDuration: reqDuration,
	}
	return res, "", ""
}

func testIPLatency(ctx context.Context, ip string, port int, delay int, scanMode string) (*TestResult, string, string) {
	isHTTPing := scanMode == scanModeHTTPing
	attempts := 10
	if isHTTPing {
		attempts = 3
	}
	mul := 1.0
	if isHTTPing {
		mul = latencyMultiplier(scanModeHTTPing, isTLSPort(port))
	}
	effectiveDelay := int(float64(delay) * mul)
	dialerTimeout := time.Duration(delay) * time.Millisecond
	if delay <= 0 {
		dialerTimeout = 3 * time.Second
	}
	dialer := &net.Dialer{Timeout: dialerTimeout}
	successCount := 0
	failureCount := 0
	lastFailure := ""
	var totalLatency time.Duration
	minLatency := time.Duration(1<<63 - 1)
	maxLatency := time.Duration(0)

	for i := 0; i < attempts; i++ {
		select {
		case <-ctx.Done():
			return nil, "test_canceled", ctx.Err().Error()
		default:
		}

		var latency time.Duration
		if isHTTPing {
			latency, lastFailure = measureHTTPTTFB(ctx, ip, port, effectiveDelay)
			if latency < 0 {
				failureCount++
				continue
			}
		} else {
			start := time.Now()
			conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(ip, strconv.Itoa(port)))
			if err != nil {
				failureCount++
				lastFailure = err.Error()
				continue
			}
			latency = time.Since(start)
			if delay > 0 && latency > time.Duration(delay)*time.Millisecond {
				conn.Close()
				failureCount++
				lastFailure = fmt.Sprintf("latency %s exceeds delay %dms", latency, delay)
				continue
			}
			conn.Close()
		}
		successCount++
		totalLatency += latency
		if latency < minLatency {
			minLatency = latency
		}
		if latency > maxLatency {
			maxLatency = latency
		}
	}

	if successCount == 0 {
		if lastFailure == "" {
			lastFailure = fmt.Sprintf("all %d attempts failed", failureCount)
		}
		return nil, "latency_test_failed", lastFailure
	}

	avgLatency := totalLatency / time.Duration(successCount)
	lossRate := float64(attempts-successCount) / float64(attempts)
	return &TestResult{
		IP:         ip,
		Port:       port,
		MinLatency: minLatency,
		MaxLatency: maxLatency,
		AvgLatency: avgLatency,
		LossRate:   lossRate,
	}, "", ""
}

func measureHTTPTTFB(ctx context.Context, ip string, port int, effectiveDelay int) (time.Duration, string) {
	dialer := &net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(ip, strconv.Itoa(port)))
	if err != nil {
		return -1, err.Error()
	}
	defer conn.Close()

	scheme := "http://"
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return conn, nil
		},
	}
	if isTLSPort(port) {
		scheme = "https://"
		transport.TLSClientConfig = tlsConfigWithRootCAs("speed.cloudflare.com")
	}
	client := http.Client{
		Transport: wrapDebugTransport("official-httping-test", transport),
		Timeout:   time.Duration(effectiveDelay)*time.Millisecond + time.Second,
	}
	reqStart := time.Now()
	req, err := http.NewRequestWithContext(ctx, "GET", scheme+requestURL, nil)
	if err != nil {
		return -1, "request_create_failed"
	}
	req.Host = "speed.cloudflare.com"
	req.Header.Set("User-Agent", "Mozilla/5.0")
	req.Close = true
	resp, err := client.Do(req)
	if err != nil {
		return -1, "http_get_failed: " + err.Error()
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	ttfb := time.Since(reqStart)
	if effectiveDelay > 0 && ttfb.Milliseconds() > int64(effectiveDelay) {
		return -1, fmt.Sprintf("ttfb %s exceeds effective delay %dms", ttfb, effectiveDelay)
	}
	return ttfb, ""
}

func runOfficialTask(ctx context.Context, session *appSession, ipType int, scanMaxThreads int, port int, delay int, scanMode string, targetDC string, stopCount int, quotas []officialDCQuota) {
	ipList, err := officialCandidatePool(ipType)
	if err != nil {
		session.sendWSMessage("error", err.Error())
		return
	}
	runOfficialTaskWithPool(ctx, session, ipList, scanMaxThreads, port, delay, scanMode, targetDC, stopCount, quotas, false)
}

func officialCandidatePool(ipType int) ([]string, error) {
	filename := "ips-v4.txt"
	apiURL := "https://www.baipiao.eu.org/cloudflare/ips-v4"
	if ipType == 6 {
		filename = "ips-v6.txt"
		apiURL = "https://www.baipiao.eu.org/cloudflare/ips-v6"
	}

	content, err := getIPListContent(filename, apiURL)
	if err != nil {
		return nil, err
	}
	ipList, err := parseIPList(content)
	if err != nil {
		return nil, fmt.Errorf("解析 IP 列表失败: %w", err)
	}
	if ipType == 6 {
		return getRandomIPv6s(ipList), nil
	}
	return getRandomIPv4s(ipList), nil
}

func runOfficialTaskWithPool(ctx context.Context, session *appSession, ipList []string, scanMaxThreads int, port int, delay int, scanMode string, targetDC string, stopCount int, quotas []officialDCQuota, fromLibrary bool) {
	targetDC = normalizeOfficialTargetDC(targetDC)
	quotas = normalizeOfficialDCQuotas(quotas)
	if len(quotas) > 0 {
		targetDC = ""
		stopCount = 0
	}
	if stopCount < 0 {
		stopCount = 0
	}
	// 网络健康探针已由任务编排（runOfficialTaskFlow）全程启动，此处仅按候选数初始化复核预算
	if w := activeNetHealth.Load(); w != nil {
		w.initRecheckBudget(len(ipList))
	}

	// 并发数量 0=自动：按候选规模自适应，Web 与调度路径共用本入口
	if scanMaxThreads <= 0 {
		resolved := resolveScanThreads(scanMaxThreads, len(ipList))
		session.sendWSMessage("log", fmt.Sprintf("并发数量 0=自动：按 %d 条候选自适应为 %d 线程", len(ipList), resolved))
		scanMaxThreads = resolved
	}
	if len(ipList) > 1 {
		// 同网段最小间距乱序：降低相邻并发测同 /24 或同主域节点被上游限速/测死的概率
		spacing := shuffleMinSpacing(scanMaxThreads, len(ipList))
		smartShuffleBySubnet(ipList, spacing, subnetGroupKey, nil)
		session.sendWSMessage("log", fmt.Sprintf("候选同网段乱序：同 /24 或主域最小间距 %d", spacing))
	}
	if len(quotas) > 0 {
		session.sendWSMessage("log", fmt.Sprintf("开始扫描：%d 条记录（数据中心配额 %s）", len(ipList), formatOfficialQuotaSummary(quotas)))
	} else if targetDC == "" {
		session.sendWSMessage("log", fmt.Sprintf("开始扫描：%d 条记录", len(ipList)))
	} else if stopCount > 0 {
		session.sendWSMessage("log", fmt.Sprintf("开始扫描：%d 条记录（目标数据中心 %s，收集 %d 个后提前结束）", len(ipList), targetDC, stopCount))
	} else {
		session.sendWSMessage("log", fmt.Sprintf("开始扫描：%d 条记录（目标数据中心 %s，不提前结束）", len(ipList), targetDC))
	}

	scanner := officialScanFunc(scanOfficialIP)
	if scanMode == scanModeHTTPing {
		scanner = scanOfficialHTTP
	}
	runOfficialScanCandidatesWithQuotas(ctx, session, ipList, scanMaxThreads, port, delay, targetDC, stopCount, quotas, scanner, fromLibrary)
}

func runOfficialScanCandidates(ctx context.Context, session *appSession, ipList []string, scanMaxThreads int, port int, delay int, targetDC string, stopCount int, scanner officialScanFunc) (bool, bool) {
	return runOfficialScanCandidatesWithSource(ctx, session, ipList, scanMaxThreads, port, delay, targetDC, stopCount, scanner, false)
}

func runOfficialScanCandidatesWithSource(ctx context.Context, session *appSession, ipList []string, scanMaxThreads int, port int, delay int, targetDC string, stopCount int, scanner officialScanFunc, fromLibrary bool) (bool, bool) {
	return runOfficialScanCandidatesWithQuotas(ctx, session, ipList, scanMaxThreads, port, delay, targetDC, stopCount, nil, scanner, fromLibrary)
}

func runOfficialScanCandidatesWithQuotas(ctx context.Context, session *appSession, ipList []string, scanMaxThreads int, port int, delay int, targetDC string, stopCount int, quotas []officialDCQuota, scanner officialScanFunc, fromLibrary bool) (bool, bool) {
	targetDC = normalizeOfficialTargetDC(targetDC)
	quotas = normalizeOfficialDCQuotas(quotas)
	quotaMode := len(quotas) > 0
	quotaLimits := officialQuotaCounts(quotas)
	if quotaMode {
		targetDC = ""
		stopCount = 0
	}
	if stopCount < 0 {
		stopCount = 0
	}

	session.scanMutex.Lock()
	session.scanResults = []ScanResult{}
	session.scanMutex.Unlock()

	total := len(ipList)
	failureCounts := map[string]int{}
	failureSamples := map[string]string{}
	failureMutex := sync.Mutex{}
	recordFailure := func(category, detail string) {
		if category == "" {
			return
		}
		failureMutex.Lock()
		defer failureMutex.Unlock()
		failureCounts[category]++
		if failureSamples[category] == "" && strings.TrimSpace(detail) != "" {
			failureSamples[category] = detail
		}
	}
	var matched int64
	var quotaMutex sync.Mutex
	matchedByDC := map[string]int{}
	// shouldStop：配额模式下所有 DC 均收集到目标数量才结束；否则沿用单 DC 早停语义。
	shouldStop := func() bool {
		if quotaMode {
			quotaMutex.Lock()
			defer quotaMutex.Unlock()
			for dc, limit := range quotaLimits {
				if matchedByDC[dc] < limit {
					return false
				}
			}
			return true
		}
		if targetDC == "" || stopCount <= 0 {
			return false
		}
		return atomic.LoadInt64(&matched) >= int64(stopCount)
	}
	// acceptResult：配额模式下原子地占用某 DC 的一个名额，达到上限后丢弃后续结果。
	acceptResult := func(dc string) bool {
		dc = normalizeOfficialTargetDC(dc)
		limit, ok := quotaLimits[dc]
		if !ok {
			return false
		}
		quotaMutex.Lock()
		defer quotaMutex.Unlock()
		if matchedByDC[dc] >= limit {
			return false
		}
		matchedByDC[dc]++
		return true
	}
	session.sendWSMessage("scan_progress", map[string]interface{}{
		"current": 0,
		"total":   total,
	})
	wasCanceled, stoppedEarly := runBoundedWorkersUntil(ctx, total, scanMaxThreads, 10, func(current, total, etaSeconds int) {
		payload := map[string]interface{}{
			"current": current,
			"total":   total,
		}
		if etaSeconds >= 0 {
			// 可选字段：旧消费者忽略即可，速率不可用时省略
			payload["etaSeconds"] = etaSeconds
		}
		session.sendWSMessage("scan_progress", payload)
	}, shouldStop, func(idx int) {
		ip := ipList[idx]
		select {
		case <-ctx.Done():
			return
		default:
		}
		if shouldStop() {
			return
		}

		res, failureCategory, failureDetail := scanner(ctx, ip, port, delay)
		// 拥塞期复核：网络健康探针判定拥塞时的扫描失败，抖动等待后复核一次（预算内）
		if res == nil && congestionRecheck(ctx) {
			res, failureCategory, failureDetail = scanner(ctx, ip, port, delay)
		}
		if res == nil {
			recordFailure(failureCategory, failureDetail)
			return
		}
		select {
		case <-ctx.Done():
			return
		default:
		}
		if quotaMode {
			if !acceptResult(res.DataCenter) {
				return
			}
		} else {
			if targetDC != "" && !strings.EqualFold(strings.TrimSpace(res.DataCenter), targetDC) {
				return
			}
			atomic.AddInt64(&matched, 1)
		}

		session.scanMutex.Lock()
		session.scanResults = append(session.scanResults, *res)
		session.scanMutex.Unlock()

		session.sendWSMessage("scan_result", *res)
	})

	canceled := wasCanceled || ctx.Err() != nil
	if canceled {
		session.sendWSMessage("log", "扫描任务已终止，正在整理已扫描到的数据...")
	} else if stoppedEarly {
		if quotaMode {
			quotaMutex.Lock()
			parts := make([]string, 0, len(quotas))
			for _, quota := range quotas {
				parts = append(parts, fmt.Sprintf("%s %d/%d", quota.DC, matchedByDC[quota.DC], quota.Count))
			}
			quotaMutex.Unlock()
			session.sendWSMessage("log", fmt.Sprintf("已按数据中心配额收集完成（%s），提前结束扫描", strings.Join(parts, "、")))
		} else {
			session.sendWSMessage("log", fmt.Sprintf("已收集到 %d 个 %s 数据中心的 IP，提前结束扫描", atomic.LoadInt64(&matched), targetDC))
		}
	} else if quotaMode {
		quotaMutex.Lock()
		short := make([]string, 0, len(quotas))
		for _, quota := range quotas {
			if got := matchedByDC[quota.DC]; got < quota.Count {
				short = append(short, fmt.Sprintf("%s %d/%d", quota.DC, got, quota.Count))
			}
		}
		quotaMutex.Unlock()
		if len(short) > 0 {
			session.sendWSMessage("log", fmt.Sprintf("数据中心候选不足：%s（已用尽候选）", strings.Join(short, "、")))
		}
	}

	session.scanMutex.Lock()
	resultsCount := len(session.scanResults)
	session.scanMutex.Unlock()

	if resultsCount == 0 {
		if canceled {
			session.sendWSMessage("log", "扫描任务已终止，当前没有可整理的有效 IP。")
			return wasCanceled, stoppedEarly
		}
		if quotaMode {
			dcs := strings.Join(officialQuotaDCs(quotas), "、")
			if fromLibrary {
				session.sendWSMessage("error", fmt.Sprintf("数据中心库中 %s 的 IP 均不可用，请更新数据中心库后重试。", dcs))
			} else {
				session.sendWSMessage("error", fmt.Sprintf("未在配置的数据中心（%s）找到可用 IP，请调整配额或数据中心后重试。", dcs))
			}
			return wasCanceled, stoppedEarly
		}
		if targetDC != "" {
			if fromLibrary {
				session.sendWSMessage("error", fmt.Sprintf("数据中心库中 %s 的 IP 均不可用，请更新数据中心库后重试。", targetDC))
			} else {
				session.sendWSMessage("error", fmt.Sprintf("未在数据中心 %s 找到可用 IP，请更换数据中心后重试。", targetDC))
			}
			return wasCanceled, stoppedEarly
		}
		session.sendWSMessage("error", "扫描结束或被终止，但未发现任何有效IP。")
		return wasCanceled, stoppedEarly
	}

	session.scanMutex.Lock()
	sort.Slice(session.scanResults, func(i, j int) bool {
		return session.scanResults[i].TCPDuration < session.scanResults[j].TCPDuration
	})
	scanCopy := append([]ScanResult(nil), session.scanResults...)
	session.scanMutex.Unlock()

	dcMap := make(map[string]*DataCenterInfo)
	for _, res := range scanCopy {
		if _, ok := dcMap[res.DataCenter]; !ok {
			dcMap[res.DataCenter] = &DataCenterInfo{
				DataCenter: res.DataCenter,
				DCCountry:  res.DCCountry,
				City:       res.City,
				IPCount:    0,
				MinLatency: 999999,
			}
		}
		info := dcMap[res.DataCenter]
		info.IPCount++
		lat := int(res.TCPDuration / time.Millisecond)
		if lat < info.MinLatency {
			info.MinLatency = lat
		}
	}

	var dcList []DataCenterInfo
	for _, info := range dcMap {
		dcList = append(dcList, *info)
	}
	sort.Slice(dcList, func(i, j int) bool {
		return dcList[i].MinLatency < dcList[j].MinLatency
	})

	session.setScanFailureSummary(formatFailureSummary("扫描失败分类", failureCounts, failureSamples))
	session.sendWSMessage("scan_complete_wait_dc", dcList)
	return wasCanceled, stoppedEarly
}

func runDetailedTest(ctx context.Context, session *appSession, selectedDC string, port int, delay int, scanMode string, deferR2Upload bool) {
	var selectedDCs []string
	if strings.TrimSpace(selectedDC) != "" {
		selectedDCs = []string{selectedDC}
	}
	runDetailedTestForDCs(ctx, session, selectedDCs, port, delay, scanMode, deferR2Upload, nil)
}

// runDetailedTestForDCs 对指定数据中心执行详细测试；selectedDCs 为空表示全部 DC。
// quotas 非空时按数据中心截取到配额数量，并仅测试配置的 DC。
func runDetailedTestForDCs(ctx context.Context, session *appSession, selectedDCs []string, port int, delay int, scanMode string, deferR2Upload bool, quotas []officialDCQuota) {
	quotas = normalizeOfficialDCQuotas(quotas)
	quotaMode := len(quotas) > 0
	quotaLimits := officialQuotaCounts(quotas)
	selectedSet := make(map[string]bool, len(selectedDCs))
	for _, dc := range selectedDCs {
		if dc = normalizeOfficialTargetDC(dc); dc != "" {
			selectedSet[dc] = true
		}
	}
	filterAll := len(selectedSet) == 0 && !quotaMode

	var testIPList []string
	scanByIP := make(map[string]ScanResult)
	dcCounts := map[string]int{}
	session.scanMutex.Lock()
	for _, res := range session.scanResults {
		dc := normalizeOfficialTargetDC(res.DataCenter)
		if quotaMode {
			limit, ok := quotaLimits[dc]
			if !ok || dcCounts[dc] >= limit {
				continue
			}
			dcCounts[dc]++
		} else if !filterAll && !selectedSet[dc] {
			continue
		}
		testIPList = append(testIPList, res.IP)
		scanByIP[res.IP] = res
	}
	session.scanMutex.Unlock()

	dcLabel := strings.Join(selectedDCs, "、")
	if quotaMode {
		dcLabel = strings.Join(officialQuotaDCs(quotas), "、")
	}
	if len(testIPList) == 0 {
		if dcLabel == "" {
			session.sendWSMessage("error", "没有找到可测试的 IP 地址")
		} else {
			session.sendWSMessage("error", fmt.Sprintf("数据中心 %s 未找到可测试的 IP 地址", dcLabel))
		}
		return
	}

	if len(testIPList) > 1 {
		// 同网段最小间距乱序（详细测试同为扫描类阶段）：只改被测顺序，结果展示仍按延迟排序
		spacing := shuffleMinSpacing(50, len(testIPList))
		smartShuffleBySubnet(testIPList, spacing, subnetGroupKey, nil)
		session.sendWSMessage("log", fmt.Sprintf("详细测试同网段乱序：同 /24 或主域最小间距 %d", spacing))
	}

	if dcLabel == "" {
		session.sendWSMessage("log", fmt.Sprintf("开始测试：全部数据中心，%d 个 IP", len(testIPList)))
	} else {
		session.sendWSMessage("log", fmt.Sprintf("开始测试：%s，%d 个 IP", dcLabel, len(testIPList)))
	}

	var results []TestResult
	var resMutex sync.Mutex
	failureCounts := map[string]int{}
	failureSamples := map[string]string{}
	failureMutex := sync.Mutex{}
	recordFailure := func(category, detail string) {
		if category == "" {
			return
		}
		failureMutex.Lock()
		defer failureMutex.Unlock()
		failureCounts[category]++
		if failureSamples[category] == "" && strings.TrimSpace(detail) != "" {
			failureSamples[category] = detail
		}
	}

	total := len(testIPList)
	session.sendWSMessage("test_progress", map[string]interface{}{
		"current": 0,
		"total":   total,
	})
	wasCanceled := runBoundedWorkers(ctx, total, 50, 5, func(current, total, _ int) {
		session.sendWSMessage("test_progress", map[string]interface{}{
			"current": current,
			"total":   total,
		})
	}, func(idx int) {
		ip := testIPList[idx]
		select {
		case <-ctx.Done():
			return
		default:
		}

		res, failureCategory, failureDetail := testIPLatency(ctx, ip, port, delay, scanMode)
		// 拥塞期复核：网络健康探针判定拥塞时的延迟测试失败，抖动等待后复核一次（预算内）
		if res == nil && congestionRecheck(ctx) {
			res, failureCategory, failureDetail = testIPLatency(ctx, ip, port, delay, scanMode)
		}
		if res == nil {
			recordFailure(failureCategory, failureDetail)
			return
		}
		select {
		case <-ctx.Done():
			return
		default:
		}
		if scan, ok := scanByIP[ip]; ok {
			res.DataCenter = scan.DataCenter
			res.DCCountry = scan.DCCountry
			res.Region = scan.Region
			res.City = scan.City
		}
		session.sendWSMessage("test_result", *res)

		resMutex.Lock()
		results = append(results, *res)
		resMutex.Unlock()
	})

	if wasCanceled || ctx.Err() != nil {
		session.sendWSMessage("log", "详细测试已被终止，正在呈现当前可用测试结果...")
		return
	}
	if len(results) == 0 {
		session.sendWSMessage("error", "详细测试完成，但没有任何 IP 通过延迟测试。")
		return
	}

	sortOfficialTestResults(results)
	if quotaMode {
		results = capOfficialTestResultsByDC(results, quotas)
	}
	if len(results) == 0 {
		session.sendWSMessage("error", "详细测试完成，但没有任何 IP 通过延迟测试。")
		return
	}

	session.testMutex.Lock()
	session.testResults = append([]TestResult(nil), results...)
	session.testMutex.Unlock()

	session.sendWSMessage("test_complete", results)
	if !deferR2Upload {
		triggerManualR2Upload(session, officialResultRows(nil, results, scanMode))
	}
}

// capOfficialTestResultsByDC 按配额截取详细测试结果；结果需先按质量排序，保证保留每个 DC 最优的若干条。
func capOfficialTestResultsByDC(results []TestResult, quotas []officialDCQuota) []TestResult {
	limits := officialQuotaCounts(quotas)
	counts := make(map[string]int, len(limits))
	out := make([]TestResult, 0, len(results))
	for _, res := range results {
		dc := normalizeOfficialTargetDC(res.DataCenter)
		limit, ok := limits[dc]
		if !ok || counts[dc] >= limit {
			continue
		}
		counts[dc]++
		out = append(out, res)
	}
	return out
}

func formatFailureSummary(title string, counts map[string]int, samples map[string]string) string {
	if len(counts) == 0 {
		return title + ": 没有记录到失败原因。"
	}
	keys := make([]string, 0, len(counts))
	for key := range counts {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		sample := strings.TrimSpace(samples[key])
		if len(sample) > 160 {
			sample = sample[:160] + "..."
		}
		if sample != "" {
			parts = append(parts, fmt.Sprintf("%s=%d（示例: %s）", key, counts[key], sample))
			continue
		}
		parts = append(parts, fmt.Sprintf("%s=%d", key, counts[key]))
	}
	return title + ": " + strings.Join(parts, "; ")
}

func sumFailureCounts(counts map[string]int) int {
	total := 0
	for _, count := range counts {
		total += count
	}
	return total
}

func sortOfficialTestResults(results []TestResult) {
	sort.Slice(results, func(i, j int) bool {
		if results[i].LossRate != results[j].LossRate {
			return results[i].LossRate < results[j].LossRate
		}
		minI := latencyDisplayMilliseconds(results[i].MinLatency)
		minJ := latencyDisplayMilliseconds(results[j].MinLatency)
		if minI != minJ {
			return minI < minJ
		}
		maxI := latencyDisplayMilliseconds(results[i].MaxLatency)
		maxJ := latencyDisplayMilliseconds(results[j].MaxLatency)
		if maxI != maxJ {
			return maxI < maxJ
		}
		avgI := latencyDisplayMilliseconds(results[i].AvgLatency)
		avgJ := latencyDisplayMilliseconds(results[j].AvgLatency)
		if avgI != avgJ {
			return avgI < avgJ
		}
		return results[i].IP < results[j].IP
	})
}

func latencyDisplayMilliseconds(value time.Duration) int64 {
	return int64((value + time.Millisecond/2) / time.Millisecond)
}
