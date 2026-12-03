package disk

import "sync"

// Audited 在真实设备外面包一层参照审计。每一条管理/写命令都先让
// reference.Model 独立给出“规范预期”，再执行真实设备，然后对照：
//   - 成功/失败是否一致；
//   - 失败时错误类别是否一致；
//   - 成功后区域状态、写指针、写指针有效性是否一致。
//
// 任何一次不一致都会被记录，测试结束时可要求“零分歧”。
type Audited struct {
	dev *Device
	ref Reference
	mu  sync.Mutex // 串行化“参照判定→真实执行→对照”，保证两边观察顺序一致

	mismatches []Mismatch
	cmds       int64
}

// Reference 是参照模型需要实现的最小接口（由 internal/reference 实现），
// 放在 disk 包内以避免循环依赖。
type Reference interface {
	Open(id, lruID int) Expect
	Close(id int) Expect
	Finish(id, lruID int) Expect
	Reset(id int) Expect
	SetReadOnly(id int) Expect
	SetOffline(id int) Expect
	Write(id int, off int64, n int, lruID int) Expect
	Read(id int, off, n int64) Expect
	Snapshot() map[int]Expect
}

// Expect 是参照模型对一条命令的预期。
type Expect struct {
	OK       bool
	ErrClass error
	State    State
	WP       int64
	WPValid  bool
}

func (e Expect) String() string {
	if !e.OK {
		return "expect error " + e.ErrClass.Error()
	}
	return "expect ok state=" + e.State.Name() + " wp=" + itoa(e.WP) + " wpValid=" + btoa(e.WPValid)
}

// Mismatch 记录一次盘与参照的分歧。
type Mismatch struct {
	Command  string `json:"command"`
	ZoneID   int    `json:"zoneId"`
	Detail   string `json:"detail"`
	Expected string `json:"expected"`
	Actual   string `json:"actual"`
}

// NewAudited 包装一台设备和它的参照模型。
func NewAudited(dev *Device, ref Reference) *Audited {
	return &Audited{dev: dev, ref: ref}
}

// Device 暴露被包装设备。
func (a *Audited) Device() *Device { return a.dev }

// lruImplicitLocked 选出设备眼中最久未使用（lastCmd 最小）的隐式打开区域，
// 交给参照做同构决策。必须与 Device.manageOpenResourcesLocked 的选择完全一致。
// 调用时必须持有 a.mu（此时不会有其它命令并发改设备）。
func (a *Audited) lruImplicitLocked() int {
	victim := -1
	var oldest int64
	first := true
	for _, z := range a.dev.zones {
		if z.info.Type != ZoneSWR || z.info.State != StImpOpen {
			continue
		}
		if first || z.lastCmd < oldest {
			victim, oldest, first = z.info.ID, z.lastCmd, false
		}
	}
	return victim
}

func (a *Audited) record(cmd string, id int, exp Expect, gotOK bool, gotErr error, got ZoneInfo) {
	a.cmds++
	if exp.OK != gotOK {
		a.mismatches = append(a.mismatches, Mismatch{
			Command: cmd, ZoneID: id, Detail: "成功/失败与规范不符",
			Expected: exp.String(), Actual: actualStr(gotOK, gotErr, got),
		})
		return
	}
	if !gotOK {
		if Classify(gotErr) != Classify(exp.ErrClass) {
			a.mismatches = append(a.mismatches, Mismatch{
				Command: cmd, ZoneID: id, Detail: "错误类别与规范不符",
				Expected: exp.String(), Actual: actualStr(gotOK, gotErr, got),
			})
		}
		return
	}
	if got.State != exp.State || got.WP != exp.WP || got.WPValid != exp.WPValid {
		a.mismatches = append(a.mismatches, Mismatch{
			Command: cmd, ZoneID: id, Detail: "成功后状态/写指针与规范不符",
			Expected: exp.String(), Actual: actualStr(gotOK, gotErr, got),
		})
	}
}

func actualStr(ok bool, err error, z ZoneInfo) string {
	if !ok {
		return "actual error " + Classify(err).Error()
	}
	return "actual ok state=" + z.State.Name() + " wp=" + itoa(z.WP) + " wpValid=" + btoa(z.WPValid)
}

func itoa(i int64) string {
	if i == 0 {
		return "0"
	}
	neg := i < 0
	var b [20]byte
	pos := len(b)
	for i != 0 {
		r := i % 10
		if r < 0 {
			r = -r
		}
		pos--
		b[pos] = byte('0' + r)
		i /= 10
	}
	if neg {
		pos--
		b[pos] = '-'
	}
	return string(b[pos:])
}

func btoa(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// check 串行执行“参照预期 → 真实命令 → 对照”。
func (a *Audited) check(cmd string, id int, exp Expect, run func() error) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	err := run()
	a.record(cmd, id, exp, err == nil, err, a.dev.reportOne(id))
	return err
}

// reportOne 读取单个区域描述符，调用方负责串行化。
func (d *Device) reportOne(id int) ZoneInfo {
	if id < 0 || id >= len(d.zones) {
		return ZoneInfo{ID: id, State: StOffline}
	}
	return d.zones[id].info
}

func (a *Audited) Open(id int) error {
	a.mu.Lock()
	exp := a.ref.Open(id, a.lruImplicitLocked())
	a.mu.Unlock()
	return a.check("OPEN", id, exp, func() error { return a.dev.Open(id) })
}

func (a *Audited) Close(id int) error {
	a.mu.Lock()
	exp := a.ref.Close(id)
	a.mu.Unlock()
	return a.check("CLOSE", id, exp, func() error { return a.dev.Close(id) })
}

func (a *Audited) Finish(id int) error {
	a.mu.Lock()
	exp := a.ref.Finish(id, a.lruImplicitLocked())
	a.mu.Unlock()
	return a.check("FINISH", id, exp, func() error { return a.dev.Finish(id) })
}

func (a *Audited) Reset(id int) error {
	a.mu.Lock()
	exp := a.ref.Reset(id)
	a.mu.Unlock()
	return a.check("RESET", id, exp, func() error { return a.dev.Reset(id) })
}

func (a *Audited) SetReadOnly(id int) error {
	a.mu.Lock()
	exp := a.ref.SetReadOnly(id)
	a.mu.Unlock()
	return a.check("SET_READONLY", id, exp, func() error { return a.dev.SetReadOnly(id) })
}

func (a *Audited) SetOffline(id int) error {
	a.mu.Lock()
	exp := a.ref.SetOffline(id)
	a.mu.Unlock()
	return a.check("SET_OFFLINE", id, exp, func() error { return a.dev.SetOffline(id) })
}

func (a *Audited) Write(id int, off int64, p []byte) error {
	a.mu.Lock()
	exp := a.ref.Write(id, off, len(p), a.lruImplicitLocked())
	a.mu.Unlock()
	return a.check("WRITE", id, exp, func() error { return a.dev.Write(id, off, p) })
}

func (a *Audited) Read(id int, off, n int64) ([]byte, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	exp := a.ref.Read(id, off, n)
	data, err := a.dev.Read(id, off, n)
	a.record("READ", id, exp, err == nil, err, a.dev.reportOne(id))
	return data, err
}

func (a *Audited) WriteConv(id int, off int64, p []byte) error {
	return a.dev.WriteConv(id, off, p)
}

func (a *Audited) ReadConv(id int, off, n int64) ([]byte, error) {
	return a.dev.Read(id, off, n)
}

func (a *Audited) Report() []ZoneInfo { return a.dev.Report() }
func (a *Audited) Stats() Stats       { return a.dev.Stats() }
func (a *Audited) Config() Config     { return a.dev.Config() }
func (a *Audited) Counts() (int, int) { return a.dev.Counts() }

// Mismatches 返回累计分歧的副本。
func (a *Audited) Mismatches() []Mismatch {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]Mismatch, len(a.mismatches))
	copy(out, a.mismatches)
	return out
}

// CommandsChecked 返回已对照的命令数。
func (a *Audited) CommandsChecked() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cmds
}

// Reconcile 用参照快照对盘做一次全量对账（独立于增量命令记录）。
func (a *Audited) Reconcile() []Mismatch {
	a.mu.Lock()
	defer a.mu.Unlock()
	snap := a.ref.Snapshot()
	var out []Mismatch
	for id, exp := range snap {
		got := a.dev.reportOne(id)
		if got.State != exp.State || got.WP != exp.WP || got.WPValid != exp.WPValid {
			out = append(out, Mismatch{
				Command: "RECONCILE", ZoneID: id, Detail: "全量对账发现状态/写指针分歧",
				Expected: exp.String(), Actual: actualStr(true, nil, got),
			})
		}
	}
	return out
}
