// Package selftest 跑固定种子的一个月写入/删除模拟，并产出严格的对照报告：
// 盘的每条命令都与规范参照模型比对、随机读取逐字节校验、索引与盘对账。
package selftest

import (
	"fmt"
	"strings"

	"zonesim/internal/disk"
	"zonesim/internal/simulator"
	"zonesim/internal/storage"
)

// Report 是一次自测的结构化结论。
type Report struct {
	Policy          string             `json:"policy"`
	Events          int                `json:"events"`
	Stations        int                `json:"stations"`
	VirtualDays     int                `json:"virtualDays"`
	CommandsChecked int64              `json:"commandsChecked"`
	Mismatches      []disk.Mismatch    `json:"mismatches"`
	Reconcile       []disk.Mismatch    `json:"reconcile"`
	Consistency     []storage.ZoneDiff `json:"consistency"`
	BytesChecked    int                `json:"bytesChecked"`
	BytesBad        int                `json:"bytesBad"`
	LiveFiles       int                `json:"liveFiles"`
	TotalPuts       int                `json:"totalPuts"`
	Rejected        int64              `json:"rejectedCommands"`
	ImplicitCloses  int64              `json:"implicitCloses"`
	Waste           storage.WasteStats `json:"waste"`
	SeqUsed         int64              `json:"seqUsed"`
	SeqCapacity     int64              `json:"seqCapacity"`
	IndexSpilled    bool               `json:"indexSpilled"`
	OK              bool               `json:"ok"`
}

// Run 用给定种子与尾块策略跑完整自测。
func Run(seed int64, policy storage.TailPolicy) (*simulator.Simulation, *Report, error) {
	cfg := simulator.DefaultConfig(seed, policy)
	sim, err := simulator.Build(cfg)
	if err != nil {
		return nil, nil, err
	}
	if err := sim.Run(); err != nil {
		return sim, nil, err
	}
	rep, err := RunOn(sim, cfg)
	return sim, rep, err
}

// RunOn 对一个已经跑完（或正在复用）的模拟实例做全部对照检查并生成报告。
func RunOn(sim *simulator.Simulation, cfg simulator.Config) (*Report, error) {
	aud := sim.Device()
	st := sim.Store()

	rep := &Report{
		Policy:          cfg.Tail.Name(),
		Events:          cfg.VirtualDays * cfg.EventsPerDay,
		Stations:        cfg.Stations,
		VirtualDays:     cfg.VirtualDays,
		CommandsChecked: aud.CommandsChecked(),
		Mismatches:      aud.Mismatches(),
		Reconcile:       aud.Reconcile(),
		Consistency:     st.CheckConsistency(),
	}

	// 逐字节校验：抽 200 个存活文件，再全量校验所有文件的 SHA 与重组长度。
	checked, bad, err := sim.VerifyBytes(200)
	if err != nil {
		return nil, fmt.Errorf("逐字节校验失败: %w", err)
	}
	rep.BytesChecked, rep.BytesBad = checked, bad

	snap := st.Snapshot()
	rep.LiveFiles = snap.LiveFiles
	rep.TotalPuts = snap.TotalFiles
	rep.Waste = snap.Waste
	rep.SeqUsed = snap.SeqUsedBytes
	rep.SeqCapacity = snap.SeqCapacity
	rep.IndexSpilled = snap.IndexSpilled

	dstats := aud.Stats()
	rep.Rejected = dstats.CommandsRejected
	rep.ImplicitCloses = dstats.ImplicitCloses

	rep.OK = len(rep.Mismatches) == 0 && len(rep.Reconcile) == 0 &&
		len(rep.Consistency) == 0 && rep.BytesBad == 0
	return rep, nil
}

// RenderText 把报告渲染成可读文本。
func RenderText(rep *Report) string {
	var b strings.Builder
	line := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	line("================ 分区顺序写盘 自测对照报告 ================")
	line("尾块策略:     %s", rep.Policy)
	line("虚拟跨度:     %d 天 / %d 工位 / %d 个事件", rep.VirtualDays, rep.Stations, rep.Events)
	line("规范命令对照: %d 条命令全部比对", rep.CommandsChecked)
	line("  其中被盘拒绝的命令: %d 条（均为规范要求拒绝的场景）", rep.Rejected)
	line("  设备自动关闭隐式区: %d 次", rep.ImplicitCloses)
	line("逐命令状态机分歧: %d", len(rep.Mismatches))
	line("全量对账分歧:     %d", len(rep.Reconcile))
	line("索引/盘一致性差异: %d", len(rep.Consistency))
	line("逐字节读取校验: 抽查 %d 个存活扫描件，不一致 %d 个", rep.BytesChecked, rep.BytesBad)
	line("文件: 累计写入 %d，存活 %d", rep.TotalPuts, rep.LiveFiles)
	line("顺序区占用: %d / %d 字节", rep.SeqUsed, rep.SeqCapacity)
	line("索引溢出到顺序区: %v", rep.IndexSpilled)
	line("空间浪费统计（字节）:")
	line("  补空策略等价补零浪费: %d", rep.Waste.PaddingWaste)
	line("  拼包策略实际浪费:     %d", rep.Waste.PackingWaste)
	line("  区域容量尾部浪费:     %d", rep.Waste.CapacityTailWaste)
	line("  待回收死数据:         %d", rep.Waste.DeadBytes)
	if rep.OK {
		line("结论: ✅ 全部通过——盘从未接受不合规写入，所有读回逐字节一致。")
	} else {
		line("结论: ❌ 存在分歧，见上方明细。")
		for _, m := range rep.Mismatches {
			line("  [CMD] %s 区域%d %s | %s | %s", m.Command, m.ZoneID, m.Detail, m.Expected, m.Actual)
		}
		for _, m := range rep.Reconcile {
			line("  [REC] %s", m.Detail)
		}
		for _, d := range rep.Consistency {
			line("  [IDX] 区域%d %s", d.ZoneID, d.Detail)
		}
	}
	line("==========================================================")
	return b.String()
}
