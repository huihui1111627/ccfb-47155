package storage

import (
	"fmt"
	"time"

	"zonesim/internal/disk"
)

// persistIndexLocked 把当前索引与区域账本压成快照写入普通区域。
// 已删除文件不进快照（删除即从持久索引移除），使索引规模只随存活文件增长，
// 这是控制普通区域/溢出区占用的关键。
func (s *Store) persistIndexLocked() error {
	files := make(map[int64]FileMeta, len(s.files))
	for id, fm := range s.files {
		files[id] = *fm // map 中已无已删除文件
	}
	zu := make(map[int]ZoneUsage, len(s.zoneUsage))
	for id, u := range s.zoneUsage {
		zu[id] = *u
	}
	rec := snapshotRecord{
		NextID:    s.nextID,
		Files:     files,
		ZoneUsage: zu,
		SpillZone: s.idx.spillZone,
	}
	n, spill, err := s.idx.save(rec)
	if err != nil {
		return err
	}
	if spill >= 0 {
		// 新溢出区标记为仅索引，数据分配器不得再使用它。
		if u2, ok := s.zoneUsage[spill]; ok {
			u2.IndexOnly = true
		}
		s.dataZones[spill] = false
		s.idx.spillZone = spill
	}
	_ = n
	return nil
}

// Load 在重启场景下从盘上恢复存储层状态。
func (s *Store) Load() error {
	rec, err := s.idx.load()
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID = rec.NextID
	s.files = map[int64]*FileMeta{}
	s.runtime = map[int64]fileRuntime{} // 哈希不持久化，重启后由校验方重新计算
	for id, fm := range rec.Files {
		meta := fm
		s.files[id] = &meta
	}
	s.zoneUsage = map[int]*ZoneUsage{}
	for id, u := range rec.ZoneUsage {
		uu := u
		s.zoneUsage[id] = &uu
	}
	if rec.SpillZone >= 0 {
		s.idx.spillZone = rec.SpillZone
		s.dataZones[rec.SpillZone] = false
		if u, ok := s.zoneUsage[rec.SpillZone]; ok {
			u.IndexOnly = true
		}
	}
	// 从盘报告恢复当前写入区域：找一个处于打开态的数据区；
	// 没有打开区时，下一次写入会按需重新打开。
	s.curZone = -1
	for _, zi := range s.dev.Report() {
		if zi.Type != disk.ZoneSWR || !s.dataZones[zi.ID] {
			continue
		}
		if zi.State == disk.StImpOpen || zi.State == disk.StExpOpen {
			s.curZone = zi.ID
			break
		}
	}
	return nil
}

// Snapshot 组装给网页与测试报告使用的只读快照。
func (s *Store) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()

	snap := Snapshot{
		TailPolicy:    s.policy.Name(),
		TotalFiles:    len(s.files),
		Files:         map[int64]FileMeta{},
		Zones:         make([]ZoneUsage, 0, len(s.zoneUsage)),
		GeneratedAt:   time.Now(),
		IndexSpilled:  s.idx.spillZone >= 0,
		ConvUsedBytes: s.idx.convUsed(),
		ConvCapacity:  int64(s.cfg.NConvZones) * s.cfg.ZoneCapacity,
		SeqCapacity:   int64(s.cfg.NSeqZones) * s.cfg.ZoneCapacity,
	}
	var liveBytes, seqUsed, padWaste, packWaste, tailWaste, dead int64
	u := int64(s.cfg.MinWrite)
	// map 中只保留存活文件。
	for id, fm := range s.files {
		snap.Files[id] = *fm
		snap.LiveFiles++
		liveBytes += fm.Size
		// 补空策略的等价浪费：每个存活文件尾部不足一单位的零头都要补零。
		if r := fm.Size % u; r != 0 {
			padWaste += u - r
		}
	}
	for id, zu := range s.zoneUsage {
		cp := *zu
		if s.idx.spillZone == id {
			cp.IndexOnly = true
		}
		snap.Zones = append(snap.Zones, cp)
		seqUsed += zu.Used
		if !zu.IndexOnly {
			dead += zu.Used - zu.LiveBytes
			// 几何尾部：容量内剩余不足一个写入单位的部分永远写不进去。
			if rem := s.cfg.ZoneCapacity - zu.Used; rem > 0 && rem < u {
				tailWaste += rem
			}
		}
	}
	// 拼包策略实际浪费：已落盘单位中不属于存活文件的字节，可由
	// “已写整单位字节 - 存活文件在顺序区的逻辑字节” 得到。
	packWaste = max64(0, seqUsed-liveBytesInSeqZones(s.files))
	snap.LiveBytes = liveBytes
	snap.SeqUsedBytes = seqUsed
	snap.IndexSnapshotSz = int(s.idx.convUsed())
	snap.Waste = WasteStats{
		PaddingWaste:      padWaste,
		PackingWaste:      packWaste,
		CapacityTailWaste: tailWaste,
		DeadBytes:         dead,
		PendingBytes:      int64(len(s.pending)),
	}
	return snap
}

func liveBytesInSeqZones(files map[int64]*FileMeta) int64 {
	var n int64
	for _, fm := range files {
		for _, ex := range fm.Extents {
			n += ex.Len
		}
	}
	return n
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// ZoneDiff 是一个区域上“索引账本”与“盘实际状态”的差异。
type ZoneDiff struct {
	ZoneID     int    `json:"zoneId"`
	State      string `json:"state"`
	Detail     string `json:"detail"`
	IndexWP    int64  `json:"indexWp"`
	DiskWP     int64  `json:"diskWp"`
	IndexState string `json:"indexState"`
	DiskState  string `json:"diskState"`
}

// CheckConsistency 对账（需求 5）：把存储层索引/账本与盘报告逐区域比对，
// 返回所有对不上的区域及具体差在哪。空切片表示完全一致。
func (s *Store) CheckConsistency() []ZoneDiff {
	s.mu.Lock()
	defer s.mu.Unlock()
	report := s.dev.Report()
	diff := []ZoneDiff{}
	byID := map[int]disk.ZoneInfo{}
	for _, zi := range report {
		byID[zi.ID] = zi
	}
	for id, zu := range s.zoneUsage {
		zi, ok := byID[id]
		if !ok {
			diff = append(diff, ZoneDiff{ZoneID: id, Detail: "索引里有该区域，盘报告里不存在"})
			continue
		}
		// 1) 写指针对账：索引记录的已用量必须等于盘的写指针偏移。
		if zi.WPValid && zi.WP != zu.Used {
			diff = append(diff, ZoneDiff{
				ZoneID: id, State: zi.State.CN(),
				Detail:  fmt.Sprintf("写指针对不上：索引已用 %d，盘写指针 %d", zu.Used, zi.WP),
				IndexWP: zu.Used, DiskWP: zi.WP,
				IndexState: "索引", DiskState: zi.State.Name(),
			})
		}
		// 2) 状态对账：索引认为在写的区域，盘不应是离线/只读等。
		if zi.State == disk.StOffline || zi.State == disk.StReadOnly {
			if zu.Refs > 0 {
				diff = append(diff, ZoneDiff{
					ZoneID: id, State: zi.State.CN(),
					Detail: fmt.Sprintf("区域已%s，但索引仍有 %d 个存活引用", zi.State.CN(), zu.Refs),
				})
			}
		}
		// 3) 区段合法性：每个存活区段都要落在盘的已写范围之内。
		for _, fm := range s.files {
			for _, ex := range fm.Extents {
				if ex.Zone != id {
					continue
				}
				if ex.Off < 0 || ex.Len <= 0 || ex.Off+ex.Len > s.cfg.ZoneCapacity {
					diff = append(diff, ZoneDiff{
						ZoneID: id, State: zi.State.CN(),
						Detail: fmt.Sprintf("扫描件 %d 的区段越界: off=%d len=%d", fm.ID, ex.Off, ex.Len),
					})
				} else if zi.WPValid && ex.Off+ex.Len > zi.WP {
					diff = append(diff, ZoneDiff{
						ZoneID: id, State: zi.State.CN(),
						Detail: fmt.Sprintf("扫描件 %d 的区段落在写指针之后: off=%d len=%d wp=%d",
							fm.ID, ex.Off, ex.Len, zi.WP),
						IndexWP: zu.Used, DiskWP: zi.WP,
					})
				}
			}
		}
		// 4) 引用账自洽：LiveBytes 不得超过已用量。
		if zu.LiveBytes > zu.Used {
			diff = append(diff, ZoneDiff{
				ZoneID: id, State: zi.State.CN(),
				Detail: fmt.Sprintf("引用账自相矛盾：存活字节 %d > 已用 %d", zu.LiveBytes, zu.Used),
			})
		}
	}
	return diff
}

// Files 返回当前文件元数据副本（网页用）。
func (s *Store) Files() map[int64]FileMeta {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[int64]FileMeta, len(s.files))
	for id, fm := range s.files {
		out[id] = *fm
	}
	return out
}

// Runtime 返回某文件的运行期信息（哈希、创建时间），重启后哈希可能为空。
func (s *Store) Runtime(id int64) (fileRuntime, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rt, ok := s.runtime[id]
	return rt, ok
}

// Device 暴露底层审计盘（测试与网页取报告用）。
func (s *Store) Device() *disk.Audited { return s.dev }
