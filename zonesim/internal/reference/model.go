// Package reference 是“严格按规范描述”的区域状态参照模型。
// 它不保存任何数据，只独立维护每个顺序区域的状态与写指针，
// 用 ZBC-2 第 5 章的命令×状态表逐条判定每个命令应当成功还是报错、
// 成功后应当迁移到什么状态，供审计层与真实模拟器逐命令对照。
package reference

import (
	"zonesim/internal/disk"
)

type rz struct {
	state disk.State
	wp    int64
}

// Model 是与一块 disk.Device 并行运行的规范参照，实现 disk.Reference 接口。
type Model struct {
	cfg   disk.Config
	zones map[int]*rz
}

// New 根据盘的 REPORT 建立参照（普通区域不纳入状态机）。
func New(cfg disk.Config, report []disk.ZoneInfo) *Model {
	m := &Model{cfg: cfg, zones: map[int]*rz{}}
	for _, zi := range report {
		if zi.Type == disk.ZoneSWR {
			m.zones[zi.ID] = &rz{state: zi.State, wp: zi.WP}
		}
	}
	return m
}

func (m *Model) counts() (open, active int) {
	for _, z := range m.zones {
		if z.state == disk.StImpOpen || z.state == disk.StExpOpen {
			open++
			active++
		} else if z.state == disk.StClosed {
			active++
		}
	}
	return
}

// manageOpen 对应 ZBC-2 4.4.3.2.6：决定一个尚未打开的区域能否进入打开态。
// 这是与设备实现相互独立的第二份实现，专门用于交叉验证。审计层把设备按
// LRU 选出的隐式打开受害者 lruID 传进来，两边据此做同构的自动关闭决策。
// 顺序：先判激活上限（关闭不改变 active 数，故 active 满且目标未激活时直接失败），
// 再判打开上限（可通过关闭一个隐式区把 open 数降到上限以内）。
func (m *Model) manageOpen(target *rz, lruID int) error {
	open, active := m.counts()
	// 严格镜像设备 Device.manageOpenResourcesLocked 的判定顺序：
	// 先无条件判激活上限，再判打开上限。
	if active >= m.cfg.MaxActive {
		return disk.ErrInsufficientResources
	}
	if open < m.cfg.MaxOpen {
		return nil
	}
	// 打开数到上限：若能自动关闭一个隐式打开区，则腾出一个 open 名额。
	if lruID >= 0 {
		if z, ok := m.zones[lruID]; ok && z.state == disk.StImpOpen {
			if z.wp == 0 {
				z.state = disk.StEmpty
			} else {
				z.state = disk.StClosed
			}
			return nil
		}
	}
	return disk.ErrInsufficientResources
}

func okExp(s disk.State, wp int64, wpValid bool) disk.Expect {
	return disk.Expect{OK: true, State: s, WP: wp, WPValid: wpValid}
}
func badExp(e error) disk.Expect { return disk.Expect{OK: false, ErrClass: e} }

func (m *Model) get(id int) (*rz, error) {
	z, ok := m.zones[id]
	if !ok {
		return nil, disk.ErrBadZone
	}
	return z, nil
}

// Open 参照：ZBC-2 表 17。
func (m *Model) Open(id int, lruID int) disk.Expect {
	z, err := m.get(id)
	if err != nil {
		return badExp(disk.ErrBadZone)
	}
	switch z.state {
	case disk.StReadOnly:
		return badExp(disk.ErrReadOnly)
	case disk.StOffline:
		return badExp(disk.ErrOffline)
	case disk.StExpOpen, disk.StFull:
		return okExp(z.state, z.wp, z.state != disk.StFull)
	case disk.StImpOpen:
		// 已隐式打开：OPEN 只把它转成显式打开，不新增 open/active 计数，
		// 因此不做资源检查，必然成功。
		z.state = disk.StExpOpen
		return okExp(disk.StExpOpen, z.wp, true)
	}
	if e := m.manageOpen(z, lruID); e != nil {
		return badExp(e)
	}
	z.state = disk.StExpOpen
	return okExp(z.state, z.wp, true)
}

// Close 参照：ZBC-2 表 15。
func (m *Model) Close(id int) disk.Expect {
	z, err := m.get(id)
	if err != nil {
		return badExp(disk.ErrBadZone)
	}
	switch z.state {
	case disk.StReadOnly:
		return badExp(disk.ErrReadOnly)
	case disk.StOffline:
		return badExp(disk.ErrOffline)
	case disk.StEmpty, disk.StClosed, disk.StFull:
		return okExp(z.state, z.wp, z.state != disk.StFull)
	}
	if z.wp == 0 {
		z.state = disk.StEmpty
	} else {
		z.state = disk.StClosed
	}
	return okExp(z.state, z.wp, true)
}

// Finish 参照：ZBC-2 表 16 + 4.4.3.2.4。
func (m *Model) Finish(id int, lruID int) disk.Expect {
	z, err := m.get(id)
	if err != nil {
		return badExp(disk.ErrBadZone)
	}
	switch z.state {
	case disk.StReadOnly:
		return badExp(disk.ErrReadOnly)
	case disk.StOffline:
		return badExp(disk.ErrOffline)
	case disk.StFull:
		return okExp(disk.StFull, m.cfg.ZoneCapacity, false)
	case disk.StImpOpen, disk.StExpOpen:
	default: // EMPTY / CLOSED 先隐式打开
		if e := m.manageOpen(z, lruID); e != nil {
			return badExp(e)
		}
	}
	z.state = disk.StFull
	z.wp = m.cfg.ZoneCapacity
	return okExp(disk.StFull, z.wp, false)
}

// Reset 参照：ZBC-2 表 27。
func (m *Model) Reset(id int) disk.Expect {
	z, err := m.get(id)
	if err != nil {
		return badExp(disk.ErrBadZone)
	}
	switch z.state {
	case disk.StReadOnly:
		return badExp(disk.ErrReadOnly)
	case disk.StOffline:
		return badExp(disk.ErrOffline)
	case disk.StEmpty:
		return okExp(disk.StEmpty, 0, true)
	}
	z.state = disk.StEmpty
	z.wp = 0
	return okExp(disk.StEmpty, 0, true)
}

func (m *Model) SetReadOnly(id int) disk.Expect {
	z, err := m.get(id)
	if err != nil {
		return badExp(disk.ErrBadZone)
	}
	if z.state == disk.StOffline {
		return badExp(disk.ErrOffline)
	}
	z.state = disk.StReadOnly
	return okExp(disk.StReadOnly, z.wp, false)
}

func (m *Model) SetOffline(id int) disk.Expect {
	z, err := m.get(id)
	if err != nil {
		return badExp(disk.ErrBadZone)
	}
	z.state = disk.StOffline
	return okExp(disk.StOffline, z.wp, false)
}

// Write 参照：ZBC-2 4.4.3.4.1 + 状态机。
func (m *Model) Write(id int, off int64, n int, lruID int) disk.Expect {
	z, err := m.get(id)
	if err != nil {
		return badExp(disk.ErrBadZone)
	}
	switch z.state {
	case disk.StReadOnly:
		return badExp(disk.ErrReadOnly)
	case disk.StOffline:
		return badExp(disk.ErrOffline)
	case disk.StFull:
		return badExp(disk.ErrFull)
	}
	if n == 0 || n%m.cfg.MinWrite != 0 {
		return badExp(disk.ErrUnalignedWrite)
	}
	if off != z.wp {
		return badExp(disk.ErrInvalidWritePointer)
	}
	if off+int64(n) > m.cfg.ZoneSize {
		return badExp(disk.ErrWriteBoundary)
	}
	if off+int64(n) > m.cfg.ZoneCapacity {
		return badExp(disk.ErrBeyondCapacity)
	}
	switch z.state {
	case disk.StEmpty, disk.StClosed:
		if e := m.manageOpen(z, lruID); e != nil {
			return badExp(e)
		}
		z.state = disk.StImpOpen
	}
	z.wp += int64(n)
	if z.wp == m.cfg.ZoneCapacity {
		z.state = disk.StFull
		return okExp(disk.StFull, z.wp, false)
	}
	return okExp(z.state, z.wp, true)
}

// Read 参照：ZBC-2 4.4.3.4.2。只判断是否允许读，不校验数据内容。
func (m *Model) Read(id int, off, n int64) disk.Expect {
	z, err := m.get(id)
	if err != nil {
		return badExp(disk.ErrBadZone)
	}
	if z.state == disk.StOffline {
		return badExp(disk.ErrOffline)
	}
	if off < 0 || n <= 0 || off+n > m.cfg.ZoneSize {
		return badExp(disk.ErrBadArg)
	}
	if off+n > m.cfg.ZoneCapacity {
		return badExp(disk.ErrBeyondCapacity)
	}
	if z.state != disk.StFull && off+n > z.wp {
		if !m.cfg.URSWRZ {
			return badExp(disk.ErrReadInvalidData)
		}
	}
	wpValid := z.state != disk.StFull && z.state != disk.StReadOnly && z.state != disk.StOffline
	return okExp(z.state, z.wp, wpValid)
}

// Snapshot 返回参照当前状态（审计层做全量对账用）。
func (m *Model) Snapshot() map[int]disk.Expect {
	out := map[int]disk.Expect{}
	for id, z := range m.zones {
		wpValid := z.state != disk.StFull && z.state != disk.StReadOnly && z.state != disk.StOffline
		out[id] = disk.Expect{OK: true, State: z.state, WP: z.wp, WPValid: wpValid}
	}
	return out
}
