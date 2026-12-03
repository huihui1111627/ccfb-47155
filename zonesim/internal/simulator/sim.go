// Package simulator 在同一进程里模拟多个扫描工位并发写入/删除档案扫描件，
// 使用固定随机种子保证每次运行完全可复现，并记录打开区域数量随时间的变化。
package simulator

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/rand"
	"sync"

	"zonesim/internal/disk"
	"zonesim/internal/storage"
)

// Config 控制一个月模拟的规模与节奏。
type Config struct {
	Seed         int64 // 固定随机种子
	Stations     int   // 并发扫描工位数
	VirtualDays  int   // 模拟跨度（天）
	EventsPerDay int   // 每个虚拟天产生的写入/删除事件数
	MaxFileUnits int64 // 单文件最大字节数（按写入单位倍数）
	DeleteEvery  int   // 平均每多少次写入插一次删除，0 表示不删
	Tail         storage.TailPolicy
	// 磁盘几何
	ZoneSize     int64
	ZoneCapacity int64
	MinWrite     int
	NSeqZones    int
	NConvZones   int
	MaxOpen      int
	MaxActive    int
	URSWRZ       bool
}

// DefaultConfig 给出一套能在一个月内触发跨区、写满、自动关闭与回收的参数。
func DefaultConfig(seed int64, tail storage.TailPolicy) Config {
	return Config{
		Seed: seed, Stations: 4, VirtualDays: 30, EventsPerDay: 50,
		// 文件以 1..10 个写入单位为主，三分之二带一个不足单位的零头，
		// 平均约 1.4KB。约每 4 次写入删一张旧扫描件：既持续产生可回收死数据、
		// 触发存储层整区回收与压实，又保留足够存活文件以压测跨区与索引。
		MaxFileUnits: 10, DeleteEvery: 4,
		Tail: tail,
		// 顺序区域容量 3584B（地址范围 4096B，容量<范围），24 个顺序区
		// 其中 1 个预留给索引溢出；2 个普通区域放索引。打开/激活上限刻意
		// 设得较小，以频繁触发存储层的关区/封口/回收决策。
		// 顺序区域容量 31744B（地址范围 32768B，容量<范围）。较大的单区让
		// 大多数扫描件落在一个区内、显著减少索引区段碎片；40 个顺序区中
		// 6 个预留给索引溢出池，2 个普通区域放索引。打开/激活上限刻意设小，
		// 以频繁触发存储层的关区/封口/回收决策。
		ZoneSize: 32768, ZoneCapacity: 31744, MinWrite: 256,
		NSeqZones: 80, NConvZones: 2, MaxOpen: 4, MaxActive: 8,
		URSWRZ: false,
	}
}

// Sample 是时间序列上的一个采样点。
type Sample struct {
	VirtualSec int64 `json:"virtualSec"`
	Open       int   `json:"open"`
	Active     int   `json:"active"`
	LiveFiles  int   `json:"liveFiles"`
	SeqUsed    int64 `json:"seqUsed"`
}

// PutRecord 记录每次写入，供测试逐字节复核。
type PutRecord struct {
	ID     int64
	Size   int64
	SHA256 string
	Data   []byte
}

// Simulation 持有一次模拟运行的全部状态。
type Simulation struct {
	mu sync.Mutex

	cfg   Config
	dev   *disk.Audited
	store *storage.Store
	rng   *rand.Rand

	secPerVirtualDay int64
	virtualSec       int64
	samples          []Sample
	puts             map[int64]PutRecord
	deleted          map[int64]bool
	eventsDone       int
	totalEvents      int

	// 故障注入：让少量区域变只读/离线，验证状态机与对账。
	faultsInjected int
}

// Build 只建盘与存储层，不跑负载（网页交互模式用）。
func Build(cfg Config) (*Simulation, error) {
	dcfg := disk.Config{
		ZoneSize: cfg.ZoneSize, ZoneCapacity: cfg.ZoneCapacity,
		MinWrite: cfg.MinWrite, NSeqZones: cfg.NSeqZones, NConvZones: cfg.NConvZones,
		MaxOpen: cfg.MaxOpen, MaxActive: cfg.MaxActive, URSWRZ: cfg.URSWRZ,
	}
	dev, err := disk.New(dcfg)
	if err != nil {
		return nil, err
	}
	ref := newReferenceFor(dcfg, dev.Report())
	aud := disk.NewAudited(dev, ref)
	store, err := storage.New(aud, cfg.Tail)
	if err != nil {
		return nil, err
	}
	return &Simulation{
		cfg: cfg, dev: aud, store: store,
		rng:              rand.New(rand.NewSource(cfg.Seed)),
		secPerVirtualDay: 86400,
		puts:             map[int64]PutRecord{}, deleted: map[int64]bool{},
	}, nil
}

// Device / Store 供网页与测试访问。
func (s *Simulation) Device() *disk.Audited { return s.dev }
func (s *Simulation) Store() *storage.Store { return s.store }
func (s *Simulation) Samples() []Sample {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := append([]Sample(nil), s.samples...)
	return out
}
func (s *Simulation) Puts() map[int64]PutRecord { s.mu.Lock(); defer s.mu.Unlock(); return s.puts }
func (s *Simulation) IsDeleted(id int64) bool   { s.mu.Lock(); defer s.mu.Unlock(); return s.deleted[id] }
func (s *Simulation) VirtualSec() int64         { s.mu.Lock(); defer s.mu.Unlock(); return s.virtualSec }
func (s *Simulation) Progress() (done, total int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.eventsDone, s.totalEvents
}

// fileData 用种子派生确定性的扫描件内容，保证重跑和跨实例一致。
func fileData(seed, id, size int64) []byte {
	b := make([]byte, size)
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], uint64(seed))
	for off := int64(0); off < size; off += 32 {
		h := sha256.New()
		h.Write(buf[:])
		var idb [8]byte
		binary.LittleEndian.PutUint64(idb[:], uint64(id))
		h.Write(idb[:])
		var ob [8]byte
		binary.LittleEndian.PutUint64(ob[:], uint64(off))
		h.Write(ob[:])
		sum := h.Sum(nil)
		n := size - off
		if n > 32 {
			n = 32
		}
		copy(b[off:off+n], sum[:n])
	}
	return b
}

// Run 跑完整个一个月负载。事件按 ev % Stations 确定性地分配给工位，
// 这样并发调度不影响每个工位看到的事件序列，固定种子即可完整复现。
func (s *Simulation) Run() error {
	s.totalEvents = s.cfg.VirtualDays * s.cfg.EventsPerDay
	// 每个工位的通道缓冲开到它最多能收到的事件数，即使某个工位因错误
	// 提前退出，分发器也不会在发送时阻塞而死锁。
	perStation := s.totalEvents/s.cfg.Stations + 1
	stationCh := make([]chan int, s.cfg.Stations)
	var wg sync.WaitGroup
	errCh := make(chan error, s.cfg.Stations)

	for st := 0; st < s.cfg.Stations; st++ {
		stationCh[st] = make(chan int, perStation)
		wg.Add(1)
		go func(station int, ch <-chan int) {
			defer wg.Done()
			if err := s.worker(station, ch); err != nil {
				errCh <- err
			}
		}(st, stationCh[st])
	}
	for ev := 0; ev < s.totalEvents; ev++ {
		station := ev % s.cfg.Stations
		stationCh[station] <- ev
		// 推进虚拟时钟：把一个月均匀映射到事件数。
		s.mu.Lock()
		s.virtualSec = int64(ev+1) * s.secPerVirtualDay * int64(s.cfg.VirtualDays) / int64(s.totalEvents)
		s.eventsDone = ev + 1
		s.mu.Unlock()
		if ev%8 == 0 {
			s.sampleLocked()
		}
	}
	for _, ch := range stationCh {
		close(ch)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			return err
		}
	}
	// 把拼包零头在最终对账前落盘。
	if err := s.Flush(); err != nil {
		return err
	}
	s.sampleLocked()
	return nil
}

// worker 是单个扫描工位的事件循环。事件号 ev 全局唯一，
// 文件 ID 由事件号派生，因此跨运行完全可复现。
func (s *Simulation) worker(station int, ch <-chan int) error {
	// 每个工位用独立派生 RNG，保证并发下结果仍由主种子确定。
	r := rand.New(rand.NewSource(s.cfg.Seed + int64(station)*1000003))
	for ev := range ch {
		// 删除事件。
		if s.cfg.DeleteEvery > 0 && r.Intn(s.cfg.DeleteEvery) == 0 {
			if err := s.deleteOne(r); err != nil {
				return err
			}
			continue
		}
		// 写入事件：文件大小按写入单位对齐到 1..MaxFileUnits 个单位，
		// 再随机加一个不到一单位的零头，制造拼包/补空场景；少量大文件跨多区。
		units := 1 + r.Int63n(s.cfg.MaxFileUnits)
		size := units * int64(s.cfg.MinWrite)
		if r.Intn(3) != 0 {
			size += int64(1 + r.Intn(s.cfg.MinWrite-1))
		}
		id := int64(ev) + 1
		data := fileData(s.cfg.Seed, id, size)
		now := s.VirtualSec()
		meta, err := s.store.Put(fmt.Sprintf("scan_%06d.tif", id), data, now)
		if err != nil {
			return fmt.Errorf("工位 %d 写入扫描件 %d 失败: %w", station, id, err)
		}
		sum := sha256.Sum256(data)
		s.mu.Lock()
		s.puts[meta.ID] = PutRecord{ID: meta.ID, Size: size, SHA256: fmt.Sprintf("%x", sum), Data: data}
		s.mu.Unlock()
	}
	return nil
}

func (s *Simulation) deleteOne(r *rand.Rand) error {
	s.mu.Lock()
	var candidates []int64
	for id := range s.puts {
		if !s.deleted[id] {
			candidates = append(candidates, id)
		}
	}
	if len(candidates) == 0 {
		s.mu.Unlock()
		return nil
	}
	id := candidates[r.Intn(len(candidates))]
	// 在锁内先认领删除，避免两个工位并发选中同一张扫描件。
	s.deleted[id] = true
	s.mu.Unlock()

	if err := s.store.Delete(id); err != nil {
		// 删除失败要回滚认领标记。
		s.mu.Lock()
		delete(s.deleted, id)
		s.mu.Unlock()
		return err
	}
	return nil
}

// Flush 让存储层把拼包零头落盘（存储层在换区时也会自动 flush）。
func (s *Simulation) Flush() error {
	return s.store.FlushPending()
}

func (s *Simulation) sampleLocked() {
	open, active := s.dev.Counts()
	snap := s.store.Snapshot()
	s.mu.Lock()
	s.samples = append(s.samples, Sample{
		VirtualSec: s.virtualSec, Open: open, Active: active,
		LiveFiles: snap.LiveFiles, SeqUsed: snap.SeqUsedBytes,
	})
	s.mu.Unlock()
}

// InjectFault 让指定顺序区域进入只读或离线，用于验证对账与错误路径。
func (s *Simulation) InjectFault(zoneID int, offline bool) error {
	if offline {
		return s.dev.SetOffline(zoneID)
	}
	return s.dev.SetReadOnly(zoneID)
}

// VerifyBytes 随机抽若干存活扫描件，逐字节与写入时内容比对。
func (s *Simulation) VerifyBytes(sampleN int) (checked int, bad int, err error) {
	rng := rand.New(rand.NewSource(s.cfg.Seed + 777))
	s.mu.Lock()
	var ids []int64
	for id, rec := range s.puts {
		if !s.deleted[id] {
			ids = append(ids, id)
			_ = rec
		}
	}
	s.mu.Unlock()
	if len(ids) == 0 {
		return 0, 0, nil
	}
	rng.Shuffle(len(ids), func(i, j int) { ids[i], ids[j] = ids[j], ids[i] })
	if sampleN > 0 && len(ids) > sampleN {
		ids = ids[:sampleN]
	}
	for _, id := range ids {
		got, err := s.store.Read(id)
		if err != nil {
			return checked, bad, err
		}
		s.mu.Lock()
		want := s.puts[id].Data
		s.mu.Unlock()
		checked++
		if !bytesEqual(got, want) {
			bad++
		}
	}
	return checked, bad, nil
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ElapsedText 把虚拟秒数转成“第 N 天”。
func ElapsedText(sec int64) string {
	days := sec / 86400
	return fmt.Sprintf("第 %d 天", days+1)
}
