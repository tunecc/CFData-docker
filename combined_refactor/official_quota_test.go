package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestValidateOfficialDCQuotas(t *testing.T) {
	if err := validateOfficialDCQuotas([]officialDCQuota{{DC: "hkg", Count: 3}, {DC: "NRT", Count: 2}}); err != nil {
		t.Fatalf("合法配额不应报错: %v", err)
	}
	if err := validateOfficialDCQuotas(nil); err != nil {
		t.Fatalf("空配额表示未启用配额，不应报错: %v", err)
	}
	cases := map[string][]officialDCQuota{
		"空 DC":  {{DC: " ", Count: 1}},
		"重复 DC": {{DC: "HKG", Count: 1}, {DC: "hkg", Count: 2}},
		"数量为 0": {{DC: "HKG", Count: 0}},
		"数量过大":  {{DC: "HKG", Count: maxOfficialDCQuotaCount + 1}},
	}
	for name, quotas := range cases {
		if err := validateOfficialDCQuotas(quotas); err == nil {
			t.Fatalf("%s 应被拒绝", name)
		}
	}
}

func TestOfficialScanQuotaCollectsAndStopsPerDC(t *testing.T) {
	ips := officialCandidateIPs(12)
	dcByIP := make(map[string]string, len(ips))
	for i, ip := range ips {
		switch i % 3 {
		case 0:
			dcByIP[ip] = "HKG"
		case 1:
			dcByIP[ip] = "NRT"
		default:
			dcByIP[ip] = "LAX"
		}
	}
	var calls int64
	session, capture := newOfficialTestSession()
	quotas := []officialDCQuota{{DC: "HKG", Count: 2}, {DC: "NRT", Count: 1}}

	wasCanceled, stoppedEarly := runOfficialScanCandidatesWithQuotas(context.Background(), session, ips, 3, 443, 500, "", 0, quotas, officialMixedScanner(dcByIP, &calls), false)
	if wasCanceled {
		t.Fatal("任务不应被取消")
	}
	if !stoppedEarly {
		t.Fatal("所有配额满足后应提前结束扫描")
	}
	results := officialSessionResults(session)
	counts := map[string]int{}
	for _, res := range results {
		counts[res.DataCenter]++
	}
	if counts["HKG"] != 2 || counts["NRT"] != 1 {
		t.Fatalf("按 DC 收集数量 = %v, want HKG=2 NRT=1", counts)
	}
	if counts["LAX"] != 0 {
		t.Fatalf("未配置的 DC 不应进入结果: %v", counts)
	}
	if !capture.contains("log", "已按数据中心配额收集完成") {
		t.Fatal("缺少配额收集完成日志")
	}
}

func TestOfficialScanQuotaReportsShortageButKeepsOtherResults(t *testing.T) {
	ips := officialCandidateIPs(6)
	dcByIP := make(map[string]string, len(ips))
	for i, ip := range ips {
		if i < 4 {
			dcByIP[ip] = "HKG"
		} else {
			dcByIP[ip] = "NRT"
		}
	}
	var calls int64
	session, capture := newOfficialTestSession()
	// NRT 只有 2 条候选，但配额要求 5 条：用尽候选后保留已有结果，不整体失败。
	quotas := []officialDCQuota{{DC: "HKG", Count: 2}, {DC: "NRT", Count: 5}}

	wasCanceled, stoppedEarly := runOfficialScanCandidatesWithQuotas(context.Background(), session, ips, 2, 443, 500, "", 0, quotas, officialMixedScanner(dcByIP, &calls), false)
	if wasCanceled || stoppedEarly {
		t.Fatalf("wasCanceled=%v stoppedEarly=%v, want false/false", wasCanceled, stoppedEarly)
	}
	results := officialSessionResults(session)
	counts := map[string]int{}
	for _, res := range results {
		counts[res.DataCenter]++
	}
	if counts["HKG"] != 2 || counts["NRT"] != 2 {
		t.Fatalf("结果数量 = %v, want HKG=2 NRT=2", counts)
	}
	if !capture.contains("log", "数据中心候选不足") {
		t.Fatal("候选不足时应记录日志")
	}
	if capture.contains("error", "未在配置的数据中心") {
		t.Fatal("仍有其他 DC 结果时不应报整体失败")
	}
}

func TestCapOfficialResultsByDC(t *testing.T) {
	results := []TestResult{
		{IP: "1", DataCenter: "HKG"},
		{IP: "2", DataCenter: "HKG"},
		{IP: "3", DataCenter: "HKG"},
		{IP: "4", DataCenter: "NRT"},
		{IP: "5", DataCenter: "LAX"},
	}
	capped := capOfficialTestResultsByDC(results, []officialDCQuota{{DC: "HKG", Count: 2}, {DC: "NRT", Count: 1}})
	if len(capped) != 3 {
		t.Fatalf("截取数量 = %d, want 3", len(capped))
	}
	if capped[0].IP != "1" || capped[1].IP != "2" || capped[2].IP != "4" {
		t.Fatalf("截取结果 = %+v", capped)
	}
}

func TestQuotaUploadRowsRespectsPerDCLimit(t *testing.T) {
	rows := []cliResultRow{
		{"ip": "1", "dc": "HKG", "speed": "5.00MB/s"},
		{"ip": "2", "dc": "HKG", "speed": "4.00MB/s"},
		{"ip": "3", "dc": "HKG", "speed": "3.00MB/s"},
		{"ip": "4", "dc": "NRT", "speed": "2.00MB/s"},
		{"ip": "5", "dc": "NRT", "speed": "1.00MB/s"},
		{"ip": "6", "dc": "LAX", "speed": "9.00MB/s"},
	}
	quotas := []officialDCQuota{{DC: "HKG", Count: 2}, {DC: "NRT", Count: 1}}

	qualified := quotaUploadRows(rows, 1.5, quotas)
	if len(qualified) != 3 {
		t.Fatalf("达标行数量 = %d, want 3（HKG=2, NRT=1）", len(qualified))
	}
	if qualified[0]["ip"] != "1" || qualified[1]["ip"] != "2" || qualified[2]["ip"] != "4" {
		t.Fatalf("达标行 = %+v", qualified)
	}

	// 无达标行时回退为每个 DC 按速度取前 count 条。
	fallback := quotaUploadRows(rows, 100, quotas)
	if len(fallback) != 3 {
		t.Fatalf("回退行数量 = %d, want 3", len(fallback))
	}
	if fallback[0]["ip"] != "1" || fallback[1]["ip"] != "2" || fallback[2]["ip"] != "4" {
		t.Fatalf("回退行 = %+v", fallback)
	}
}

func TestSelectOfficialQuotaSpeedResults(t *testing.T) {
	results := []TestResult{
		{IP: "1", DataCenter: "HKG"},
		{IP: "2", DataCenter: "NRT"},
		{IP: "3", DataCenter: "HKG"},
		{IP: "4", DataCenter: "HKG"},
	}
	selected := selectOfficialQuotaSpeedResults(results, []officialDCQuota{{DC: "HKG", Count: 2}, {DC: "NRT", Count: 1}})
	if len(selected) != 3 {
		t.Fatalf("选入测速数量 = %d, want 3", len(selected))
	}
	if selected[0].IP != "1" || selected[1].IP != "3" || selected[2].IP != "2" {
		t.Fatalf("选入顺序 = %+v", selected)
	}
}

func TestOfficialQuotaTotal(t *testing.T) {
	if got := officialQuotaTotal([]officialDCQuota{{DC: "HKG", Count: 3}, {DC: "NRT", Count: 2}}); got != 5 {
		t.Fatalf("total = %d, want 5", got)
	}
	if got := officialQuotaTotal(nil); got != 1 {
		t.Fatalf("空配额 total = %d, want 1（避免进度除零）", got)
	}
}

func TestOfficialScanQuotaLogSummary(t *testing.T) {
	quotas := []officialDCQuota{{DC: "HKG", Count: 3}, {DC: "NRT", Count: 2}}
	if got := formatOfficialQuotaSummary(quotas); got != "HKG=3、NRT=2" {
		t.Fatalf("summary = %q", got)
	}
}

// 保证新增的配额扫描入口仍按时间排序结果，供详细测试按延迟挑选。
func TestOfficialScanQuotaSortsByLatency(t *testing.T) {
	session, _ := newOfficialTestSession()
	ips := []string{"10.0.0.1", "10.0.0.2"}
	var calls int64
	scanner := func(ctx context.Context, ip string, port int, delay int) (*ScanResult, string, string) {
		atomic.AddInt64(&calls, 1)
		latency := time.Millisecond
		if ip == ips[1] {
			latency = time.Millisecond / 2
		}
		return &ScanResult{IP: ip, Port: port, DataCenter: "HKG", LatencyStr: latency.String(), TCPDuration: latency}, "", ""
	}
	runOfficialScanCandidatesWithQuotas(context.Background(), session, ips, 1, 443, 0, "", 0, []officialDCQuota{{DC: "HKG", Count: 2}}, scanner, false)
	results := officialSessionResults(session)
	if len(results) != 2 || results[0].IP != ips[1] {
		t.Fatalf("结果未按延迟排序: %+v", results)
	}
}
