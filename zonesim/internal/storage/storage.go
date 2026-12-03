package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"sync"

	"zonesim/internal/disk"
)

// pendingSeg 是零头里一段连续字节的归属（文件 ID 与长度）。
type pendingSeg struct {
	fileID int64
	len    int64
}

// Store 是档案扫描件存储层。所有方法都可被多个扫描工位 goroutine 并发调用。
type Store struct {
	dev    *disk.Audited
	cfg    disk.Config
	policy TailPolicy

	mu sync.Mutex

	files     map[int64]*FileMeta
	runtime   map[int64]fileRuntime // 不持久化的运行期信息（哈希、创建时间）
	nextID    int64
	zoneUsage map[int]*ZoneUsage // 仅顺序区域
	dataZones map[int]bool       // 可用于数据的顺序区域（排除索引溢出区）

	curZone int // 当前写入区域，-1 表示还没有

	// 拼包模式下尚未凑满一个写入单位的零头。一个零头单位里可能装着
	// 两张扫描件的头尾，因此用 pendingSegs 逐段记录字节归属，落盘时
	// 按归属给各自文件补登精确区段。
	pending      []byte
	pendingSegs  []pendingSeg
	pendingOwner int64 // 最后一个写入零头的文件 ID，仅用于删除时快速定位

	// 普通区域索引。
	idx *indexLog

	// 统计
	totalPuts int64
}

// New 创建存储层。
func New(dev *disk.Audited, policy TailPolicy) (*Store, error) {
	cfg := dev.Config()
	idx, err := newIndexLog(dev, cfg)
	if err != nil {
		return nil, err
	}
	s := &Store{
		dev:          dev,
		cfg:          cfg,
		policy:       policy,
		files:        map[int64]*FileMeta{},
		runtime:      map[int64]fileRuntime{},
		zoneUsage:    map[int]*ZoneUsage{},
		dataZones:    map[int]bool{},
		curZone:      -1,
		pending:      nil,
		pendingSegs:  nil,
		pendingOwner: -1,
		idx:          idx,
	}
	// 预留编号最大的两个顺序区域作为索引溢出池（需求 7）。数据分配器不使用
	// 它们；普通区域放不下索引快照时由 indexLog 在池内顺序写入、封口并轮换。
	var seqIDs []int
	for _, zi := range dev.Report() {
		if zi.Type == disk.ZoneSWR {
			s.zoneUsage[zi.ID] = &ZoneUsage{ZoneID: zi.ID}
			s.dataZones[zi.ID] = true
			seqIDs = append(seqIDs, zi.ID)
		}
	}
	sort.Ints(seqIDs)
	// 预留池规模取“目标 24 个”和“顺序区总数的 30%”中的较小值，
	// 保证小盘（测试几何）也留下充足的数据区。
	nReserve := 24
	if cap := len(seqIDs) * 3 / 10; cap < nReserve {
		nReserve = cap
	}
	if nReserve < 1 {
		nReserve = 1
	}
	if len(seqIDs) < nReserve {
		nReserve = len(seqIDs)
	}
	reserved := seqIDs[len(seqIDs)-nReserve:]
	for _, rid := range reserved {
		delete(s.dataZones, rid)
		if u := s.zoneUsage[rid]; u != nil {
			u.IndexOnly = true
		}
	}
	idx.reserveSpillPool(reserved)
	return s, nil
}

func (s *Store) unit() int64 { return int64(s.cfg.MinWrite) }

// Put 存入一张扫描件，返回带完整区段索引的元数据。nowSec 是虚拟时钟秒数。
func (s *Store) Put(name string, data []byte, nowSec int64) (*FileMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(data) == 0 {
		return nil, fmt.Errorf("%w: 不接受空扫描件", disk.ErrBadArg)
	}
	s.nextID++
	fm := &FileMeta{
		ID: s.nextID, Size: int64(len(data)), Extents: []Extent{},
	}
	s.files[fm.ID] = fm
	s.runtime[fm.ID] = fileRuntime{Name: name, SHA256: shaSum(data), CreatedAt: nowSec}
	s.totalPuts++

	if s.policy == TailPad {
		if err := s.writeStream(fm, data, false); err != nil {
			return nil, err
		}
	} else {
		if err := s.writeStream(fm, data, true); err != nil {
			return nil, err
		}
	}
	if err := s.persistIndexLocked(); err != nil {
		return nil, err
	}
	cp := *fm
	return &cp, nil
}

// writeStream 把 data 的字节按写入单位顺序写到盘上，必要时跨区，
// 并为 fm 登记精确到字节的区段。pack=true 时与 pending 零头拼单位。
func (s *Store) writeStream(fm *FileMeta, data []byte, pack bool) error {
	u := s.unit()
	var pos int64

	// 第一步：拼包模式下，先用新数据把上一个文件留下的零头凑成整单位。
	if pack && len(s.pending) > 0 {
		need := u - int64(len(s.pending))
		take := need
		if int64(len(data)) < take {
			take = int64(len(data))
		}
		unit := make([]byte, 0, u)
		unit = append(unit, s.pending...)
		unit = append(unit, data[:take]...)
		pos = take

		if int64(len(unit)) < u {
			// 新文件整体也填不满这个单位：零头继续缓存，追加新文件的归属段。
			s.pending = append(s.pending, data...)
			s.pendingSegs = append(s.pendingSegs, pendingSeg{fileID: fm.ID, len: int64(len(data))})
			s.pendingOwner = fm.ID
			return nil
		}

		zoneID, off, err := s.appendUnitLocked(unit)
		if err != nil {
			return err
		}
		// 按归属段给各文件补登精确区段，混装单位里各读各的、互不串字节。
		s.commitPendingSegsLocked(zoneID, off)
		if take > 0 {
			s.addExtentLocked(fm, Extent{Zone: zoneID, Off: off + u - take, Len: take})
		}
		s.pending = nil
		s.pendingSegs = nil
		s.pendingOwner = -1
	}

	// 第二步：主体按整单位写。
	for int64(len(data))-pos >= u {
		zoneID, off, err := s.appendUnitLocked(data[pos : pos+u])
		if err != nil {
			return err
		}
		s.addExtentLocked(fm, Extent{Zone: zoneID, Off: off, Len: u})
		pos += u
	}

	// 第三步：处理尾部。
	rem := data[pos:]
	if len(rem) == 0 {
		return nil
	}
	if !pack {
		// 补空模式：补零凑成整单位，区段只登记逻辑长度。
		unit := make([]byte, u)
		copy(unit, rem)
		zoneID, off, err := s.appendUnitLocked(unit)
		if err != nil {
			return err
		}
		s.addExtentLocked(fm, Extent{Zone: zoneID, Off: off, Len: int64(len(rem))})
		return nil
	}
	// 拼包模式：零头缓存，等下一张扫描件。
	s.pending = append([]byte(nil), rem...)
	s.pendingSegs = []pendingSeg{{fileID: fm.ID, len: int64(len(rem))}}
	s.pendingOwner = fm.ID
	return nil
}

// commitPendingSegsLocked 把零头中各归属段登记成精确区段。
// 起始 (zoneID, baseOff) 是这个整单位在盘上的落点。
func (s *Store) commitPendingSegsLocked(zoneID int, baseOff int64) {
	var cursor int64
	for _, seg := range s.pendingSegs {
		// 已删除文件已从 map 移除，查不到就不补登区段（字节仍写出维持对齐）。
		if f, ok := s.files[seg.fileID]; ok {
			s.addExtentLocked(f, Extent{Zone: zoneID, Off: baseOff + cursor, Len: seg.len})
		}
		cursor += seg.len
	}
}

// appendUnitLocked 把一个完整写入单位顺序写到当前区域，空间不够就跨区。
// 返回实际落点的区域号与区域内偏移。
func (s *Store) appendUnitLocked(b []byte) (zoneID int, off int64, err error) {
	u := s.unit()
	if int64(len(b)) != u {
		return 0, 0, fmt.Errorf("%w: 内部错误，提交单位长度 %d != %d", disk.ErrUnalignedWrite, len(b), u)
	}
	if err = s.ensureWritableLocked(u); err != nil {
		return 0, 0, err
	}
	zoneID = s.curZone
	off = s.zoneUsage[zoneID].Used
	if err = s.dev.Write(zoneID, off, b); err != nil {
		return 0, 0, fmt.Errorf("写区域 %d 偏移 %d 失败: %w", zoneID, off, err)
	}
	s.zoneUsage[zoneID].Used += u
	return zoneID, off, nil
}

// writeUnitToCurrentLocked 假定调用方已确保当前区域有足够空间，
// 直接把整单位写到当前区域，供 flushPending 安全使用（不会触发换区递归）。
func (s *Store) writeUnitToCurrentLocked(b []byte) (int, int64, error) {
	u := s.unit()
	if s.curZone < 0 {
		if err := s.openFreshZoneLocked(); err != nil {
			return 0, 0, err
		}
	}
	zoneID := s.curZone
	off := s.zoneUsage[zoneID].Used
	if off+u > s.cfg.ZoneCapacity {
		return 0, 0, fmt.Errorf("%w: flush 前空间检查失效", disk.ErrBeyondCapacity)
	}
	if err := s.dev.Write(zoneID, off, b); err != nil {
		return 0, 0, err
	}
	s.zoneUsage[zoneID].Used += u
	return zoneID, off, nil
}

// ensureWritableLocked 保证当前区域至少还能容纳 need 字节，必要时换区，
// 并在触碰打开/激活上限前主动关掉或写满别的区域（需求 2 的存储层策略）。
func (s *Store) ensureWritableLocked(need int64) error {
	if s.curZone >= 0 {
		zu := s.zoneUsage[s.curZone]
		if zu.Used+need <= s.cfg.ZoneCapacity {
			return nil
		}
		return s.sealAndSwitchLocked()
	}
	return s.openFreshZoneLocked()
}

// sealAndSwitchLocked 封口当前区域并打开一个新区。若还有拼包零头，
// 先在旧区（此时必然还放得下一个单位）把零头补零落盘，再封口，
// 避免零头被错误地写到新区或触发越界。
func (s *Store) sealAndSwitchLocked() error {
	if len(s.pending) > 0 {
		u := s.unit()
		if s.curZone >= 0 && s.zoneUsage[s.curZone].Used+u <= s.cfg.ZoneCapacity {
			if err := s.flushPendingInPlaceLocked(); err != nil {
				return err
			}
		}
	}
	if err := s.dev.Finish(s.curZone); err != nil {
		return err
	}
	s.curZone = -1
	return s.openFreshZoneLocked()
}

// flushPendingInPlaceLocked 把零头补零写到当前区域，不做换区判断，
// 因此不会与 ensureWritableLocked 形成递归。
func (s *Store) flushPendingInPlaceLocked() error {
	if len(s.pending) == 0 {
		return nil
	}
	u := s.unit()
	unit := make([]byte, u)
	copy(unit, s.pending)
	zoneID, off, err := s.writeUnitToCurrentLocked(unit)
	if err != nil {
		return err
	}
	s.commitPendingSegsLocked(zoneID, off)
	s.pending = nil
	s.pendingSegs = nil
	s.pendingOwner = -1
	return nil
}

// flushPendingLocked 对外的零头落盘：当前区放不下就先换区再写。
func (s *Store) flushPendingLocked() error {
	if len(s.pending) == 0 {
		return nil
	}
	u := s.unit()
	if s.curZone < 0 || s.zoneUsage[s.curZone].Used+u > s.cfg.ZoneCapacity {
		if s.curZone >= 0 {
			if err := s.dev.Finish(s.curZone); err != nil {
				return err
			}
			s.curZone = -1
		}
		if err := s.openFreshZoneLocked(); err != nil {
			return err
		}
	}
	return s.flushPendingInPlaceLocked()
}

// openFreshZoneLocked 选一个空区域并显式打开，资源不足时按策略腾位。
func (s *Store) openFreshZoneLocked() error {
	zid, err := s.pickEmptyDataZoneLocked()
	if err != nil {
		return err
	}
	// 先确保有激活名额：空区域被打开后计入 active。
	if err := s.freeActiveSlotLocked(zid); err != nil {
		return err
	}
	if err := s.dev.Open(zid); err != nil {
		return fmt.Errorf("打开区域 %d 失败: %w", zid, err)
	}
	s.curZone = zid
	return nil
}

// freeActiveSlotLocked 在 active 已满时腾一个名额。
// 策略（确定性，README 有同样说明）：
//  1. 优先 Reset 一个没有存活文件引用的 CLOSED/FULL 区域（回收死数据，active 减一）；
//  2. 否则 Finish 一个最久未写的 CLOSED 区域（数据保留可读，active 减一）；
//  3. 仍失败才把资源不足错误上交。
func (s *Store) freeActiveSlotLocked(want int) error {
	report := s.dev.Report()
	active := 0
	for _, zi := range report {
		if zi.Type == disk.ZoneSWR && (zi.State == disk.StImpOpen || zi.State == disk.StExpOpen || zi.State == disk.StClosed) {
			active++
		}
	}
	if active < s.cfg.MaxActive {
		return nil
	}
	// 策略 1：无存活引用的关闭/写满区域。
	var deadZone, oldClosed int = -1, -1
	var oldestUsed int64 = -1
	for _, zi := range report {
		if zi.Type != disk.ZoneSWR || !s.dataZones[zi.ID] {
			continue
		}
		zu := s.zoneUsage[zi.ID]
		if zu == nil {
			continue
		}
		if (zi.State == disk.StClosed || zi.State == disk.StFull) && zu.Refs == 0 && zu.Used > 0 {
			if deadZone == -1 || zi.ID < deadZone {
				deadZone = zi.ID
			}
		}
		if zi.State == disk.StClosed {
			if oldestUsed == -1 || zu.Used < oldestUsed {
				oldClosed, oldestUsed = zi.ID, zu.Used
			}
		}
	}
	if deadZone >= 0 {
		if err := s.dev.Reset(deadZone); err != nil {
			return err
		}
		s.zoneUsage[deadZone] = &ZoneUsage{ZoneID: deadZone}
		return nil
	}
	// 策略 2：把一个关闭区封口（满区本就不占 active 名额，无需处理）。
	if oldClosed >= 0 {
		if err := s.dev.Finish(oldClosed); err != nil {
			return err
		}
		return nil
	}
	return fmt.Errorf("%w: 激活区域已达上限 %d 且无可腾挪区域", disk.ErrInsufficientResources, s.cfg.MaxActive)
}

func (s *Store) pickEmptyDataZoneLocked() (int, error) {
	report := s.dev.Report()
	// 优先编号最小的 EMPTY 数据区，保证行为可复现。
	var candidate int = -1
	for _, zi := range report {
		if zi.Type != disk.ZoneSWR || !s.dataZones[zi.ID] || zi.State != disk.StEmpty {
			continue
		}
		if candidate == -1 || zi.ID < candidate {
			candidate = zi.ID
		}
	}
	if candidate >= 0 {
		return candidate, nil
	}
	// 没有空区域：自动回收一个没有存活引用的 CLOSED/FULL 区域。
	var dead int = -1
	for _, zi := range report {
		if zi.Type != disk.ZoneSWR || !s.dataZones[zi.ID] {
			continue
		}
		if zi.State != disk.StClosed && zi.State != disk.StFull {
			continue
		}
		zu := s.zoneUsage[zi.ID]
		if zu != nil && zu.Refs == 0 && zu.Used > 0 {
			if dead == -1 || zi.ID < dead {
				dead = zi.ID
			}
		}
	}
	if dead >= 0 {
		if err := s.dev.Reset(dead); err != nil {
			return 0, err
		}
		s.zoneUsage[dead] = &ZoneUsage{ZoneID: dead}
		return dead, nil
	}
	// 再尝试复用有剩余容量的 CLOSED 区域。
	for _, zi := range report {
		if zi.Type != disk.ZoneSWR || !s.dataZones[zi.ID] || zi.State != disk.StClosed {
			continue
		}
		if s.zoneUsage[zi.ID].Used < s.cfg.ZoneCapacity {
			return zi.ID, nil
		}
	}
	// 所有数据区都满且都混有存活数据：对存活率最低的满区做压实（compaction），
	// 把它仍存活的字节搬到其它区域，然后清空它得到一个空区。
	if zid, err := s.compactLocked(); err == nil {
		return zid, nil
	} else if !errors.Is(err, disk.ErrBadArg) {
		return 0, err
	}
	return 0, errors.New("没有可用于写入的顺序区域（全部写满或被索引占用）")
}

// compactLocked 选择存活率（LiveBytes/Used）最低的满区，把里面仍存活的
// 扫描件完整读到内存，清空该区域腾出空间，再把这些数据按当前尾块策略
// 顺序写回（可落到任意可用区域）。这样既能回收死数据，又不依赖“另有一个
// 空区”，且压实期间不会再递归触发分配。返回被清空、现已可复用的区域号。
func (s *Store) compactLocked() (int, error) {
	victim := -1
	var bestRatio float64 = 2.0
	for _, zi := range s.dev.Report() {
		if zi.Type != disk.ZoneSWR || !s.dataZones[zi.ID] || zi.State != disk.StFull {
			continue
		}
		zu := s.zoneUsage[zi.ID]
		if zu == nil || zu.Used == 0 {
			continue
		}
		ratio := float64(zu.LiveBytes) / float64(zu.Used)
		if ratio < bestRatio {
			bestRatio, victim = ratio, zi.ID
		}
	}
	if victim < 0 {
		return 0, fmt.Errorf("%w: 没有可压实的满区", disk.ErrBadArg)
	}
	// 1) 收集受影响的存活文件，读出完整逻辑内容，并移除它们指向 victim 的区段。
	type liveFile struct {
		id   int64
		data []byte
	}
	var affected []int64
	for id, fm := range s.files {
		for _, ex := range fm.Extents {
			if ex.Zone == victim {
				affected = append(affected, id)
				break
			}
		}
	}
	sort.Slice(affected, func(i, j int) bool { return affected[i] < affected[j] })
	lives := make([]liveFile, 0, len(affected))
	for _, id := range affected {
		fm := s.files[id]
		// 先读出完整文件（此时旧数据都还在盘上）。
		data, err := s.devReadLocked(id)
		if err != nil {
			return 0, fmt.Errorf("压实读取扫描件 %d 失败: %w", id, err)
		}
		lives = append(lives, liveFile{id, data})
		// 移除该文件所有旧区段并扣减对应区域的引用账（压实会整体重写）。
		for _, ex := range fm.Extents {
			if zu, ok := s.zoneUsage[ex.Zone]; ok {
				zu.Refs--
				zu.LiveBytes -= ex.Len
				if zu.Refs < 0 {
					zu.Refs = 0
				}
			}
		}
		fm.Extents = []Extent{}
	}
	// 2) 清空受害区，得到一个空区域（同时腾出激活名额）。
	if err := s.dev.Reset(victim); err != nil {
		return 0, err
	}
	s.zoneUsage[victim] = &ZoneUsage{ZoneID: victim}
	// 3) 把存活文件重新写回。此时已有空区，正常分配即可，不会再压实。
	for _, lf := range lives {
		fm := s.files[lf.id]
		before := len(fm.Extents)
		if err := s.writeStream(fm, lf.data, s.policy == TailPack); err != nil {
			return 0, fmt.Errorf("压实回写扫描件 %d 失败: %w", lf.id, err)
		}
		_ = before
	}
	if err := s.persistIndexLocked(); err != nil {
		return 0, err
	}
	return victim, nil
}

// devReadLocked 在持有 Store 锁的情况下直接按区段拼回一个文件（不加锁）。
func (s *Store) devReadLocked(id int64) ([]byte, error) {
	fm, ok := s.files[id]
	if !ok {
		return nil, fmt.Errorf("%w: 扫描件 %d 不存在", disk.ErrBadArg, id)
	}
	out := make([]byte, 0, fm.Size)
	for _, ex := range fm.Extents {
		b, err := s.dev.Read(ex.Zone, ex.Off, ex.Len)
		if err != nil {
			return nil, err
		}
		out = append(out, b...)
	}
	return out, nil
}

// Read 按区段逐字节拼回一张扫描件。拼包单位中即使混着两张文件的头尾，
// 这里也只按索引登记的精确长度读取，不会多读或少读。
func (s *Store) Read(id int64) ([]byte, error) {
	s.mu.Lock()
	fm, ok := s.files[id]
	s.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("%w: 扫描件 %d 不存在或已删除", disk.ErrBadArg, id)
	}
	out := make([]byte, 0, fm.Size)
	for _, ex := range fm.Extents {
		b, err := s.dev.Read(ex.Zone, ex.Off, ex.Len)
		if err != nil {
			return nil, fmt.Errorf("读取区段 区域%d+%d 长度%d 失败: %w", ex.Zone, ex.Off, ex.Len, err)
		}
		if int64(len(b)) != ex.Len {
			return nil, fmt.Errorf("读取长度不符: 期望 %d 实得 %d", ex.Len, len(b))
		}
		out = append(out, b...)
	}
	if int64(len(out)) != fm.Size {
		return nil, fmt.Errorf("重组长度 %d 与索引记录 %d 不一致", len(out), fm.Size)
	}
	return out, nil
}

// Delete 删除扫描件并释放索引引用计数；盘上的字节要等区域清空时才真正回收。
// 内存索引里直接移除该文件，持久快照因此只含存活文件，索引规模有上界。
func (s *Store) Delete(id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	fm, ok := s.files[id]
	if !ok {
		return fmt.Errorf("%w: 扫描件 %d 不存在或已删除", disk.ErrBadArg, id)
	}
	for _, ex := range fm.Extents {
		if zu, ok := s.zoneUsage[ex.Zone]; ok {
			zu.Refs--
			zu.LiveBytes -= ex.Len
			if zu.Refs < 0 {
				zu.Refs = 0
			}
		}
	}
	// 删除零头归属：被删文件在零头里的段保留为“无主字节”，落盘时计入拼包
	// 浪费，但仍须写出以维持整单位流对齐。
	for i := range s.pendingSegs {
		if s.pendingSegs[i].fileID == id {
			s.pendingSegs[i].fileID = -1
		}
	}
	if s.pendingOwner == id {
		s.pendingOwner = -1
	}
	delete(s.files, id)
	delete(s.runtime, id)
	return s.persistIndexLocked()
}

// GC 主动回收：Reset 所有没有存活引用、且不是当前写入区的 CLOSED/FULL 区域。
// 写满区域同样可以在数据全部死亡后清空复用（RESET 是 FULL 唯一的出口）。
func (s *Store) GC() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	reclaimed := 0
	for _, zi := range s.dev.Report() {
		if zi.Type != disk.ZoneSWR || zi.ID == s.curZone {
			continue
		}
		if zi.State != disk.StClosed && zi.State != disk.StFull {
			continue
		}
		zu := s.zoneUsage[zi.ID]
		if zu != nil && zu.Refs == 0 && zu.Used > 0 {
			if err := s.dev.Reset(zi.ID); err == nil {
				s.zoneUsage[zi.ID] = &ZoneUsage{ZoneID: zi.ID}
				reclaimed++
			}
		}
	}
	return reclaimed
}

// FlushPending 把拼包模式下不足一个写入单位的零头补零落盘，
// 并持久化索引（补登的最后区段必须落盘，否则重启会丢）。
func (s *Store) FlushPending() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.flushPendingLocked(); err != nil {
		return err
	}
	return s.persistIndexLocked()
}

// CurrentZone 返回当前写入区域号（-1 表示暂无）。
func (s *Store) CurrentZone() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.curZone
}

// addExtentLocked 登记区段并维护区域引用账（Refs/LiveBytes）。
func (s *Store) addExtentLocked(fm *FileMeta, ex Extent) {
	fm.Extents = append(fm.Extents, ex)
	zu := s.zoneUsage[ex.Zone]
	zu.Refs++
	zu.LiveBytes += ex.Len
}

func shaSum(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}
