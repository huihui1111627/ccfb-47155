package disk

import (
	"fmt"
	"sync"
)

// zone 是单个区域的内部状态。普通区域与顺序区域共用该结构。
type zone struct {
	info ZoneInfo
	// data 按偏移保存已写入的块。只存数据可避免为每个区域整块分配内存，
	// 同时天然支持“未写位置”与“已写位置”的区分。
	data map[int64][]byte
	// lastCmd 记录最近一次涉及该区域的命令序号，设备自动关闭隐式打开区域时
	// 据此选择最久未使用的那个（LRU）。
	lastCmd int64
}

// Device 是一整块模拟分区顺序写硬盘，可被多个 goroutine 并发访问。
type Device struct {
	mu    sync.Mutex
	cfg   Config
	zones []*zone
	seqNo int64
	stats Stats
}

// New 按配置创建一块空盘。区域地址按区域大小连续排布：
// 先放普通区域，再放顺序写必需区域。
func New(cfg Config) (*Device, error) {
	if cfg.ZoneSize <= 0 || cfg.ZoneCapacity <= 0 || cfg.MinWrite <= 0 {
		return nil, fmt.Errorf("%w: 几何参数必须为正", ErrBadArg)
	}
	if cfg.ZoneCapacity >= cfg.ZoneSize {
		return nil, fmt.Errorf("%w: 区域可用容量必须小于地址范围", ErrBadArg)
	}
	if cfg.ZoneCapacity%int64(cfg.MinWrite) != 0 || cfg.ZoneSize%int64(cfg.MinWrite) != 0 {
		return nil, fmt.Errorf("%w: 区域大小与容量都必须是最小写入单位的整数倍", ErrBadArg)
	}
	if cfg.MaxOpen <= 0 || cfg.MaxActive < cfg.MaxOpen {
		return nil, fmt.Errorf("%w: 资源上限非法（要求 0<MaxOpen<=MaxActive）", ErrBadArg)
	}
	n := cfg.NConvZones + cfg.NSeqZones
	d := &Device{cfg: cfg, zones: make([]*zone, 0, n)}
	for i := 0; i < n; i++ {
		t := ZoneConv
		if i >= cfg.NConvZones {
			t = ZoneSWR
		}
		st := StNotWP
		wpValid := false
		if t == ZoneSWR {
			st = StEmpty
			wpValid = true
		}
		d.zones = append(d.zones, &zone{
			info: ZoneInfo{
				ID:       i,
				Type:     t,
				Start:    int64(i) * cfg.ZoneSize,
				Length:   cfg.ZoneSize,
				Capacity: cfg.ZoneCapacity,
				WP:       0,
				WPValid:  wpValid,
				State:    st,
			},
			data: map[int64][]byte{},
		})
	}
	return d, nil
}

// Config 返回盘的配置。
func (d *Device) Config() Config { return d.cfg }

func (d *Device) nextCmdLocked() int64 {
	d.seqNo++
	d.stats.CommandsTotal++
	return d.seqNo
}

func (d *Device) rejectLocked(err error) error {
	d.stats.CommandsRejected++
	return err
}

func (d *Device) getZone(id int) (*zone, error) {
	if id < 0 || id >= len(d.zones) {
		return nil, fmt.Errorf("%w: 区域号 %d 不存在", ErrBadZone, id)
	}
	return d.zones[id], nil
}

func (d *Device) countLocked(pred func(State) bool) int {
	n := 0
	for _, z := range d.zones {
		if z.info.Type == ZoneSWR && pred(z.info.State) {
			n++
		}
	}
	return n
}

func isOpen(s State) bool   { return s == StImpOpen || s == StExpOpen }
func isActive(s State) bool { return isOpen(s) || s == StClosed }

// manageOpenResourcesLocked 对应 ZBC-2 4.4.3.2.6 “manage open zone resources operation”。
// explicit=true 表示 OPEN ZONE 命令（目标态显式打开），false 表示写/封口触发的隐式打开。
// 已处于打开态的区域直接成功；否则依次检查激活上限与打开上限。
func (d *Device) manageOpenResourcesLocked(z *zone, explicit bool) error {
	if isOpen(z.info.State) {
		return nil
	}
	// 新激活一个区域（EMPTY/CLOSED -> open）先受激活上限约束。
	if d.countLocked(isActive) >= d.cfg.MaxActive {
		return ErrInsufficientResources
	}
	openN := d.countLocked(isOpen)
	if openN < d.cfg.MaxOpen {
		return nil
	}
	// 打开数已到上限：标准允许设备自动关闭一个“隐式打开”的区域腾资源，
	// 显式打开的区域不能被设备替用户关掉。
	var victim *zone
	for _, cand := range d.zones {
		if cand.info.Type != ZoneSWR || cand.info.State != StImpOpen {
			continue
		}
		if victim == nil || cand.lastCmd < victim.lastCmd {
			victim = cand
		}
	}
	if victim == nil {
		return ErrInsufficientResources
	}
	victim.info.State = StClosed
	d.stats.ImplicitCloses++
	return nil
}

// Open 对应 OPEN ZONE 命令。
func (d *Device) Open(id int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	seq := d.nextCmdLocked()
	z, err := d.getZone(id)
	if err != nil {
		return d.rejectLocked(err)
	}
	if z.info.Type == ZoneConv {
		// 普通区域没有写指针与状态机，OPEN 对它没有意义，按非法区域处理。
		return d.rejectLocked(fmt.Errorf("%w: 普通区域无写指针", ErrBadZone))
	}
	z.lastCmd = seq
	switch z.info.State {
	case StReadOnly:
		return d.rejectLocked(ErrReadOnly)
	case StOffline:
		return d.rejectLocked(ErrOffline)
	case StExpOpen, StFull:
		// 标准：无操作且不报错。
		return nil
	case StImpOpen:
		// 已隐式打开：本就占用 open/active 资源，转显式不新增资源，必然成功。
		z.info.State = StExpOpen
		return nil
	}
	if err := d.manageOpenResourcesLocked(z, true); err != nil {
		return d.rejectLocked(err)
	}
	z.info.State = StExpOpen
	return nil
}

// Close 对应 CLOSE ZONE 命令。
func (d *Device) Close(id int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	seq := d.nextCmdLocked()
	z, err := d.getZone(id)
	if err != nil {
		return d.rejectLocked(err)
	}
	if z.info.Type == ZoneConv {
		return d.rejectLocked(fmt.Errorf("%w: 普通区域无写指针", ErrBadZone))
	}
	z.lastCmd = seq
	switch z.info.State {
	case StReadOnly:
		return d.rejectLocked(ErrReadOnly)
	case StOffline:
		return d.rejectLocked(ErrOffline)
	case StEmpty, StClosed, StFull:
		// 标准表 15：无操作且不报错。
		return nil
	}
	// IMP/EXP OPEN -> CLOSED；写指针仍在区域起点时按状态机回到 EMPTY。
	if z.info.WP == 0 {
		z.info.State = StEmpty
	} else {
		z.info.State = StClosed
	}
	return nil
}

// Finish 对应 FINISH ZONE（封口）：让没写满的区域提前算作写满。
func (d *Device) Finish(id int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	seq := d.nextCmdLocked()
	z, err := d.getZone(id)
	if err != nil {
		return d.rejectLocked(err)
	}
	if z.info.Type == ZoneConv {
		return d.rejectLocked(fmt.Errorf("%w: 普通区域无写指针", ErrBadZone))
	}
	z.lastCmd = seq
	switch z.info.State {
	case StReadOnly:
		return d.rejectLocked(ErrReadOnly)
	case StOffline:
		return d.rejectLocked(ErrOffline)
	case StFull:
		return nil // 无操作不报错
	case StImpOpen, StExpOpen:
		// 已打开，直接封口。
	default:
		// EMPTY / CLOSED：标准要求先做资源管理并隐式打开，再封口。
		if err := d.manageOpenResourcesLocked(z, false); err != nil {
			return d.rejectLocked(err)
		}
	}
	z.info.State = StFull
	z.info.WP = z.info.Capacity // 封口后写指针推进到容量末尾（报告时 WPValid=false）
	z.info.WPValid = false
	return nil
}

// Reset 对应 RESET WRITE POINTER（清空）：区域数据全部作废，回到空。
func (d *Device) Reset(id int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	seq := d.nextCmdLocked()
	z, err := d.getZone(id)
	if err != nil {
		return d.rejectLocked(err)
	}
	if z.info.Type == ZoneConv {
		return d.rejectLocked(fmt.Errorf("%w: 普通区域无写指针", ErrBadZone))
	}
	z.lastCmd = seq
	switch z.info.State {
	case StReadOnly:
		return d.rejectLocked(ErrReadOnly)
	case StOffline:
		return d.rejectLocked(ErrOffline)
	case StEmpty:
		return nil // 无操作不报错
	}
	z.data = map[int64][]byte{}
	z.info.WP = 0
	z.info.WPValid = true
	z.info.State = StEmpty
	return nil
}

// SetReadOnly / SetOffline 模拟介质故障导致的状态迁移。标准中这两种状态
// 只能由设备内部事件进入，且不可逆（离线为终态）。
func (d *Device) SetReadOnly(id int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	seq := d.nextCmdLocked()
	z, err := d.getZone(id)
	if err != nil {
		return d.rejectLocked(err)
	}
	if z.info.Type == ZoneConv {
		return d.rejectLocked(fmt.Errorf("%w: 普通区域无写指针", ErrBadZone))
	}
	z.lastCmd = seq
	if z.info.State == StOffline {
		return d.rejectLocked(ErrOffline)
	}
	z.info.State = StReadOnly
	z.info.WPValid = false
	return nil
}

func (d *Device) SetOffline(id int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	seq := d.nextCmdLocked()
	z, err := d.getZone(id)
	if err != nil {
		return d.rejectLocked(err)
	}
	if z.info.Type == ZoneConv {
		return d.rejectLocked(fmt.Errorf("%w: 普通区域无写指针", ErrBadZone))
	}
	z.lastCmd = seq
	z.info.State = StOffline
	z.info.WPValid = false
	return nil
}

// Write 向顺序区域写入。off 是相对区域起点的字节偏移，必须等于写指针，
// 长度必须是最小写入单位的整数倍且不可跨区、不可超过区域容量。
func (d *Device) Write(id int, off int64, p []byte) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	seq := d.nextCmdLocked()
	z, err := d.getZone(id)
	if err != nil {
		return d.rejectLocked(err)
	}
	if z.info.Type != ZoneSWR {
		return d.rejectLocked(fmt.Errorf("%w: 普通区域请用 WriteConv", ErrBadZone))
	}
	z.lastCmd = seq
	switch z.info.State {
	case StReadOnly:
		return d.rejectLocked(ErrReadOnly)
	case StOffline:
		return d.rejectLocked(ErrOffline)
	case StFull:
		return d.rejectLocked(ErrFull)
	case StEmpty, StClosed:
		if err := d.manageOpenResourcesLocked(z, false); err != nil {
			return d.rejectLocked(err)
		}
		z.info.State = StImpOpen
	case StImpOpen, StExpOpen:
		// 可写
	}
	n := int64(len(p))
	if n == 0 || n%int64(d.cfg.MinWrite) != 0 {
		return d.rejectLocked(fmt.Errorf("%w: 写长度 %d 不是最小写入单位 %d 的整数倍",
			ErrUnalignedWrite, n, d.cfg.MinWrite))
	}
	if off != z.info.WP {
		return d.rejectLocked(fmt.Errorf("%w: 起始偏移 %d 不等于写指针 %d",
			ErrInvalidWritePointer, off, z.info.WP))
	}
	if off+n > z.info.Capacity {
		// 超出容量：若同时越过区域地址范围则属于跨区/边界错误，否则视为容量不足写满。
		if off+n > z.info.Length {
			return d.rejectLocked(fmt.Errorf("%w: 写入越过区域边界", ErrWriteBoundary))
		}
		return d.rejectLocked(fmt.Errorf("%w: 剩余容量不足", ErrBeyondCapacity))
	}
	buf := make([]byte, n)
	copy(buf, p)
	z.data[off] = buf
	z.info.WP += n
	d.stats.BytesWritten += n
	if z.info.WP == z.info.Capacity {
		z.info.State = StFull
		z.info.WPValid = false
	}
	return nil
}

// WriteConv 向普通区域随机写，同样要求最小写入单位对齐（模拟物理块写）。
func (d *Device) WriteConv(id int, off int64, p []byte) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	seq := d.nextCmdLocked()
	z, err := d.getZone(id)
	if err != nil {
		return d.rejectLocked(err)
	}
	if z.info.Type != ZoneConv {
		return d.rejectLocked(fmt.Errorf("%w: 该区域不是普通区域", ErrBadZone))
	}
	z.lastCmd = seq
	n := int64(len(p))
	if n == 0 || n%int64(d.cfg.MinWrite) != 0 {
		return d.rejectLocked(fmt.Errorf("%w: 写长度不对齐", ErrUnalignedWrite))
	}
	if off < 0 || off+n > z.info.Capacity {
		return d.rejectLocked(fmt.Errorf("%w: 普通区域地址越界", ErrBeyondCapacity))
	}
	buf := make([]byte, n)
	copy(buf, p)
	// 随机写：按对齐块覆盖。块内部分写由存储层保证整块提交。
	unit := int64(d.cfg.MinWrite)
	start := off / unit
	blocks := n / unit
	for i := int64(0); i < blocks; i++ {
		z.data[(start+i)*unit] = buf[i*unit : (i+1)*unit]
	}
	return nil
}

// Read 从任意区域读取。顺序区域读未写位置时按 URSWRZ 配置处理。
func (d *Device) Read(id int, off int64, n int64) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.nextCmdLocked()
	z, err := d.getZone(id)
	if err != nil {
		return nil, d.rejectLocked(err)
	}
	if z.info.State == StOffline {
		return nil, d.rejectLocked(ErrOffline)
	}
	if off < 0 || n <= 0 || off+n > z.info.Length {
		return nil, d.rejectLocked(fmt.Errorf("%w: 读取范围越界", ErrBadArg))
	}
	out := make([]byte, n)
	if z.info.Type == ZoneConv {
		d.readMapLocked(z, off, n, out)
		return out, nil
	}
	// 顺序写必需区域
	if z.info.State == StReadOnly {
		// 只读区域仍可读。
		d.readMapLocked(z, off, n, out)
		return out, nil
	}
	if off+n > z.info.Capacity {
		return nil, d.rejectLocked(fmt.Errorf("%w: 容量之外的 LBA 不可访问", ErrBeyondCapacity))
	}
	// 与写指针比较：读到未写位置。
	if off+n > z.info.WP {
		if !d.cfg.URSWRZ {
			return nil, d.rejectLocked(fmt.Errorf("%w: 区域 %d 偏移 %d 尚未写入",
				ErrReadInvalidData, id, off))
		}
		// URSWRZ=1：未写位置返回初始化模式（全零），已写部分照常返回。
	}
	d.readMapLocked(z, off, n, out)
	return out, nil
}

// readMapLocked 把散块数据拼到 out，未命中的字节保持零值（即初始化模式）。
func (d *Device) readMapLocked(z *zone, off, n int64, out []byte) {
	unit := int64(d.cfg.MinWrite)
	first := (off / unit) * unit
	for b := first; b < off+n; b += unit {
		blk, ok := z.data[b]
		if !ok {
			continue
		}
		lo := b
		hi := b + unit
		if lo < off {
			lo = off
		}
		if hi > off+n {
			hi = off + n
		}
		copy(out[lo-off:hi-off], blk[lo-b:hi-b])
	}
}

// Report 返回全部区域描述符的副本（REPORT ZONES）。
func (d *Device) Report() []ZoneInfo {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.nextCmdLocked()
	out := make([]ZoneInfo, len(d.zones))
	for i, z := range d.zones {
		out[i] = z.info
	}
	return out
}

// Stats 返回计数快照。
func (d *Device) Stats() Stats {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stats
}

// Counts 返回当前打开区域数与激活（打开+关闭）区域数。
func (d *Device) Counts() (open, active int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.countLocked(isOpen), d.countLocked(isActive)
}
