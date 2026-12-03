package storage

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"sync"

	"zonesim/internal/disk"
)

// 普通区域索引布局（普通区域可随机写，但每次写仍按最小写入单位对齐）：
//
//	块0..headerUnits-1              索引头部
//	槽 A / 槽 B                     两个等大的快照槽，交替使用
//
// 每版快照写到“非活动槽”，完整落盘后再用一次随机写切换头部指针，
// 因此任意时刻至少有一版完整快照，原地覆盖也不会读到半截数据。
// 若单版快照连一个槽都放不下，则溢出到预留的顺序区域（见 overflowPolicy）。
const indexMagic = "ZIDX0001"

const (
	indexHeaderUnits = 4 // 头部占 4 个最小写入单位
	headerOffActive  = 8 // 当前活动槽（0=A，1=B），uint64
	headerOffGzLen   = 16
	headerOffRawLen  = 20
	headerOffSpill   = 24 // 1 表示当前快照在溢出顺序区域
	headerOffSpillID = 28
)

type snapshotRecord struct {
	NextID    int64              `json:"id"`
	Files     map[int64]FileMeta `json:"f"`
	ZoneUsage map[int]ZoneUsage  `json:"u"`
	SpillZone int                `json:"p"`
}

// indexLog 管理普通区域上的索引。
type indexLog struct {
	mu sync.Mutex

	dev       *disk.Audited
	cfg       disk.Config
	convZone  int
	slotA     int64 // 槽 A 起始偏移
	slotB     int64
	slotCap   int64 // 每个槽的字节容量
	active    int   // 当前活动槽 0/1
	spillPool []int // 预留的索引溢出顺序区域（按编号排序）
	spillZone int   // 当前溢出区域，-1 表示快照在普通区域
	gzLen     int
	rawLen    int
}

func newIndexLog(dev *disk.Audited, cfg disk.Config) (*indexLog, error) {
	report := dev.Report()
	conv := -1
	for _, zi := range report {
		if zi.Type == disk.ZoneConv {
			conv = zi.ID
			break
		}
	}
	if conv < 0 {
		return nil, fmt.Errorf("%w: 盘上没有普通区域，无法存放索引", disk.ErrBadArg)
	}
	l := &indexLog{dev: dev, cfg: cfg, convZone: conv, spillZone: -1}
	header := int64(indexHeaderUnits) * int64(cfg.MinWrite)
	l.slotA = header
	usable := cfg.ZoneCapacity - header
	l.slotCap = usable / 2
	l.slotB = l.slotA + l.slotCap
	if l.slotCap < int64(cfg.MinWrite) {
		return nil, fmt.Errorf("%w: 普通区域容量 %d 连一个索引槽都放不下", ErrIndexTooLarge, cfg.ZoneCapacity)
	}
	if !l.headerExistsLocked() {
		if err := l.initHeaderLocked(); err != nil {
			return nil, err
		}
	} else if err := l.readHeaderLocked(); err != nil {
		return nil, err
	}
	return l, nil
}

// reserveSpillPool 登记存储层预留的索引溢出区域池。
func (l *indexLog) reserveSpillPool(zoneIDs []int) {
	l.spillPool = append(l.spillPool, zoneIDs...)
}

func (l *indexLog) headerSize() int64 { return int64(indexHeaderUnits) * int64(l.cfg.MinWrite) }

func (l *indexLog) zoneByID(id int) (disk.ZoneInfo, bool) {
	for _, zi := range l.dev.Report() {
		if zi.ID == id {
			return zi, true
		}
	}
	return disk.ZoneInfo{}, false
}

// headerExistsLocked 读取普通区域第一块，判断是否已有索引魔数。
func (l *indexLog) headerExistsLocked() bool {
	u := int64(l.cfg.MinWrite)
	b, err := l.dev.ReadConv(l.convZone, 0, u)
	if err != nil {
		return false
	}
	return string(b[:8]) == indexMagic
}

func (l *indexLog) initHeaderLocked() error {
	head := make([]byte, l.headerSize())
	copy(head[0:8], indexMagic)
	return l.writeHeaderLocked(head)
}

func (l *indexLog) readHeaderLocked() error {
	u := int64(l.cfg.MinWrite)
	head := make([]byte, l.headerSize())
	for i := int64(0); i < l.headerSize()/u; i++ {
		b, err := l.dev.ReadConv(l.convZone, i*u, u)
		if err != nil {
			return err
		}
		copy(head[i*u:(i+1)*u], b)
	}
	l.active = int(binary.LittleEndian.Uint64(head[headerOffActive:]))
	l.gzLen = int(binary.LittleEndian.Uint32(head[headerOffGzLen:]))
	l.rawLen = int(binary.LittleEndian.Uint32(head[headerOffRawLen:]))
	if binary.LittleEndian.Uint32(head[headerOffSpill:]) == 1 {
		l.spillZone = int(binary.LittleEndian.Uint32(head[headerOffSpillID:]))
	}
	return nil
}

func (l *indexLog) writeHeaderLocked(head []byte) error {
	u := int64(l.cfg.MinWrite)
	for i := int64(0); i < l.headerSize()/u; i++ {
		if err := l.dev.WriteConv(l.convZone, i*u, head[i*u:(i+1)*u]); err != nil {
			return err
		}
	}
	return nil
}

func (l *indexLog) buildHeaderLocked() []byte {
	head := make([]byte, l.headerSize())
	copy(head[0:8], indexMagic)
	binary.LittleEndian.PutUint64(head[headerOffActive:], uint64(l.active))
	binary.LittleEndian.PutUint32(head[headerOffGzLen:], uint32(l.gzLen))
	binary.LittleEndian.PutUint32(head[headerOffRawLen:], uint32(l.rawLen))
	if l.spillZone >= 0 {
		binary.LittleEndian.PutUint32(head[headerOffSpill:], 1)
		binary.LittleEndian.PutUint32(head[headerOffSpillID:], uint32(l.spillZone))
	}
	return head
}

func encodeSnapshot(rec snapshotRecord) (raw, gz []byte, err error) {
	raw, err = json.Marshal(rec)
	if err != nil {
		return nil, nil, err
	}
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(raw); err != nil {
		return nil, nil, err
	}
	if err := w.Close(); err != nil {
		return nil, nil, err
	}
	return raw, buf.Bytes(), nil
}

func decodeSnapshot(gz []byte) (snapshotRecord, error) {
	var rec snapshotRecord
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return rec, err
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		return rec, err
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		return rec, err
	}
	return rec, nil
}

func padToUnit(b []byte, unit int) []byte {
	if len(b)%unit == 0 {
		return b
	}
	out := make([]byte, ((len(b)+unit-1)/unit)*unit)
	copy(out, b)
	return out
}

// save 原子地写入一版索引快照。返回 gzip 后字节数与当前溢出区域号。
func (l *indexLog) save(rec snapshotRecord) (int, int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	raw, gz, err := encodeSnapshot(rec)
	if err != nil {
		return 0, -1, err
	}
	padded := padToUnit(gz, l.cfg.MinWrite)
	l.gzLen, l.rawLen = len(gz), len(raw)

	if int64(len(padded)) <= l.slotCap {
		// 写非活动槽，再切头部指针。
		target := l.slotA
		nextActive := 0
		if l.active == 0 {
			target, nextActive = l.slotB, 1
		}
		if err := l.writeConvBlocks(target, padded); err != nil {
			return 0, -1, err
		}
		l.active = nextActive
		l.spillZone = -1
		if err := l.writeHeaderLocked(l.buildHeaderLocked()); err != nil {
			return 0, -1, err
		}
		return len(gz), -1, nil
	}
	// 单槽放不下，溢出到顺序区域。
	n, err := l.spillLocked(gz, padded)
	return n, l.spillZone, err
}

func (l *indexLog) writeConvBlocks(off int64, padded []byte) error {
	u := int64(l.cfg.MinWrite)
	for i := int64(0); i < int64(len(padded))/u; i++ {
		if err := l.dev.WriteConv(l.convZone, off+i*u, padded[i*u:(i+1)*u]); err != nil {
			return err
		}
	}
	return nil
}

// spillLocked 把快照写到溢出池中的顺序区域。快照可能超过单个区域容量，
// 因此按区域容量切成多片，顺序写满一个池区就封口并轮换到下一个空池区。
// 头部只记录首片区域；读取时按顺序跨区拼接，直到凑够 gzLen 字节。
func (l *indexLog) spillLocked(gz, padded []byte) (int, error) {
	if len(l.spillPool) == 0 {
		return 0, fmt.Errorf("%w: 没有预留索引溢出区域", ErrIndexTooLarge)
	}
	// 重置当前溢出区以便从头重写。
	if l.spillZone >= 0 {
		if _, ok := l.zoneByID(l.spillZone); ok {
			_ = l.dev.Reset(l.spillZone)
		}
	}
	u := int64(l.cfg.MinWrite)
	capUnits := l.cfg.ZoneCapacity / u
	off := 0
	firstZone := -1
	for off < len(padded) {
		// 选下一个空的池区。
		target := -1
		for _, zid := range l.spillPool {
			if zi, ok := l.zoneByID(zid); ok && zi.State == disk.StEmpty {
				target = zid
				break
			}
		}
		if target < 0 {
			return 0, fmt.Errorf("%w: 索引溢出池已用尽（%d 个区），"+
				"需要扩容普通区域或增加溢出区", ErrIndexTooLarge, len(l.spillPool))
		}
		if err := l.dev.Open(target); err != nil {
			return 0, err
		}
		// 本片最多写满一个区域容量。
		units := int64(len(padded)-off) / u
		if units > capUnits {
			units = capUnits
		}
		for i := int64(0); i < units; i++ {
			base := off + int(i)*int(u)
			if err := l.dev.Write(target, i*u, padded[base:base+int(u)]); err != nil {
				return 0, err
			}
		}
		if err := l.dev.Finish(target); err != nil {
			return 0, err
		}
		if firstZone < 0 {
			firstZone = target
		}
		off += int(units * u)
	}
	l.spillZone = firstZone
	if err := l.writeHeaderLocked(l.buildHeaderLocked()); err != nil {
		return 0, err
	}
	return len(gz), nil
}

// load 启动时按头部指针读取最新快照（普通区域槽或溢出区）。
func (l *indexLog) load() (snapshotRecord, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.headerExistsLocked() {
		return snapshotRecord{Files: map[int64]FileMeta{}, ZoneUsage: map[int]ZoneUsage{}}, nil
	}
	if err := l.readHeaderLocked(); err != nil {
		return snapshotRecord{}, err
	}
	if l.gzLen == 0 {
		return snapshotRecord{Files: map[int64]FileMeta{}, ZoneUsage: map[int]ZoneUsage{}}, nil
	}
	paddedLen := ((l.gzLen + l.cfg.MinWrite - 1) / l.cfg.MinWrite) * l.cfg.MinWrite
	buf := make([]byte, paddedLen)
	u := int64(l.cfg.MinWrite)
	if l.spillZone >= 0 {
		// 快照可能跨多个溢出区：从首片区开始，按顺序区顺序读，直到凑够长度。
		need := paddedLen
		dst := 0
		started := false
		for _, zid := range l.spillPool {
			if !started {
				if zid != l.spillZone {
					continue
				}
				started = true
			}
			zi, ok := l.zoneByID(zid)
			if !ok || zi.State != disk.StFull {
				break
			}
			take := int(zi.WP)
			if dst+take > need {
				take = need - dst
			}
			for off := 0; off < take; off += l.cfg.MinWrite {
				b, err := l.dev.Read(zid, int64(off), u)
				if err != nil {
					return snapshotRecord{}, err
				}
				copy(buf[dst+off:], b)
			}
			dst += take
			if dst >= need {
				break
			}
		}
		if dst < need {
			return snapshotRecord{}, fmt.Errorf("索引溢出分片不完整：实得 %d，需要 %d", dst, need)
		}
	} else {
		slot := l.slotA
		if l.active == 1 {
			slot = l.slotB
		}
		for i := 0; i < paddedLen/l.cfg.MinWrite; i++ {
			b, err := l.dev.ReadConv(l.convZone, slot+int64(i)*u, u)
			if err != nil {
				return snapshotRecord{}, err
			}
			copy(buf[i*l.cfg.MinWrite:], b)
		}
	}
	return decodeSnapshot(buf[:l.gzLen])
}

// convUsed 供存储层报告普通区域占用（按槽容量口径）。
func (l *indexLog) convUsed() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.gzLen == 0 {
		return 0
	}
	return int64(indexHeaderUnits)*int64(l.cfg.MinWrite) + l.slotCap
}

/*
overflowPolicy —— 普通区域放不下索引时怎么办（需求 7 的明确策略）：

1. 每版索引先 gzip 压缩并按最小写入单位补齐；
2. 普通区域划成头部 + A/B 两个等大快照槽，新版本永远写非活动槽，
   完整落盘后用一次随机写切换头部指针，崩溃也能回退到上一版完整快照；
3. 当单版快照连一个槽都放不下时，写入存储层预留的顺序“索引溢出区”，
   该区域只存索引、不参与数据分配；顺序区域不能改写，故每次溢出前整区
   RESET 后重新顺序写并封口，头部记录溢出标记与区域号；
4. 读路径（含进程重启后的 Load）按头部标记决定读普通区域槽还是溢出区；
5. 若压缩后单版快照连一个顺序区域容量都放不下，返回 ErrIndexTooLarge：
   这是硬性容量上限，必须增加普通区域或对索引做水平分片，模拟器不静默丢索引。
*/
