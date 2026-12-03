package disk_test

import (
	"errors"
	"testing"

	"zonesim/internal/disk"
	"zonesim/internal/reference"
)

func testCfg() disk.Config {
	return disk.Config{
		ZoneSize: 4096, ZoneCapacity: 3584, MinWrite: 256,
		NSeqZones: 8, NConvZones: 1, MaxOpen: 2, MaxActive: 4, URSWRZ: false,
	}
}

func newAudited(t *testing.T, cfg disk.Config) (*disk.Audited, *reference.Model) {
	t.Helper()
	dev, err := disk.New(cfg)
	if err != nil {
		t.Fatalf("disk.New: %v", err)
	}
	ref := reference.New(cfg, dev.Report())
	return disk.NewAudited(dev, ref), ref
}

// TestStateMatrix 用规范表逐格验证 OPEN/CLOSE/FINISH/RESET 在七种状态上的结果。
func TestStateMatrix(t *testing.T) {
	aud, _ := newAudited(t, testCfg())
	// 顺序区域从编号 1 开始（0 是普通区域）。
	const z = 1

	type step struct {
		cmd       string
		wantErr   error // nil 表示应成功或无操作
		wantState disk.State
	}
	check := func(name string, st step) {
		t.Helper()
		var err error
		switch st.cmd {
		case "open":
			err = aud.Open(z)
		case "close":
			err = aud.Close(z)
		case "finish":
			err = aud.Finish(z)
		case "reset":
			err = aud.Reset(z)
		}
		if st.wantErr == nil && err != nil {
			t.Fatalf("%s: 期望成功，得到 %v", name, err)
		}
		if st.wantErr != nil && !errors.Is(err, st.wantErr) {
			t.Fatalf("%s: 期望错误 %v，得到 %v", name, st.wantErr, err)
		}
		got := aud.Report()[z]
		if got.State != st.wantState {
			t.Fatalf("%s: 期望状态 %s，得到 %s", name, st.wantState.Name(), got.State.Name())
		}
	}

	// EMPTY 上：CLOSE 无操作仍 EMPTY；OPEN -> EXP_OPEN；再 OPEN 无操作。
	check("close-on-empty", step{"close", nil, disk.StEmpty})
	check("open-empty", step{"open", nil, disk.StExpOpen})
	check("open-again", step{"open", nil, disk.StExpOpen})
	// CLOSE 一个写指针仍在起点的显式打开区域 -> EMPTY（状态机 ZC3->ZC1）。
	check("close-exp-at-zero", step{"close", nil, disk.StEmpty})

	// 写一点数据进入隐式打开，再验证各命令。
	if err := aud.Write(z, 0, make([]byte, 256)); err != nil {
		t.Fatalf("首次写入失败: %v", err)
	}
	if got := aud.Report()[z].State; got != disk.StImpOpen {
		t.Fatalf("首次写后应为隐式打开，得到 %s", got.Name())
	}
	check("implicit-to-explicit", step{"open", nil, disk.StExpOpen})
	check("close-explicit", step{"close", nil, disk.StClosed})
	check("reopen-closed", step{"open", nil, disk.StExpOpen})
	// FINISH 让没写满的区域提前算写满。
	check("finish-early", step{"finish", nil, disk.StFull})
	check("open-full-noop", step{"open", nil, disk.StFull})
	check("close-full-noop", step{"close", nil, disk.StFull})
	check("finish-full-noop", step{"finish", nil, disk.StFull})
	// FULL 上写必须报错。
	if err := aud.Write(z, aud.Report()[z].Capacity-256, make([]byte, 256)); !errors.Is(err, disk.ErrFull) {
		t.Fatalf("写满区写应报 ErrFull，得到 %v", err)
	}
	// RESET 回到 EMPTY。
	check("reset-full", step{"reset", nil, disk.StEmpty})
	check("reset-empty-noop", step{"reset", nil, disk.StEmpty})
}

// TestReadOnlyOffline 验证故障态的命令拒绝矩阵。
func TestReadOnlyOffline(t *testing.T) {
	aud, _ := newAudited(t, testCfg())
	const z = 1
	if err := aud.Write(z, 0, make([]byte, 256)); err != nil {
		t.Fatal(err)
	}
	if err := aud.SetReadOnly(z); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		fn   func() error
	}{
		{"write", func() error { return aud.Write(z, 256, make([]byte, 256)) }},
		{"finish", func() error { return aud.Finish(z) }},
		{"open", func() error { return aud.Open(z) }},
		{"close", func() error { return aud.Close(z) }},
		{"reset", func() error { return aud.Reset(z) }},
	} {
		if err := tc.fn(); !errors.Is(err, disk.ErrReadOnly) {
			t.Fatalf("只读区 %s 应报 ErrReadOnly，得到 %v", tc.name, err)
		}
	}
	// 只读仍可读。
	if _, err := aud.Read(z, 0, 256); err != nil {
		t.Fatalf("只读区读失败: %v", err)
	}
	if err := aud.SetOffline(z); err != nil {
		t.Fatal(err)
	}
	if _, err := aud.Read(z, 0, 256); !errors.Is(err, disk.ErrOffline) {
		t.Fatalf("离线区读应报 ErrOffline，得到 %v", err)
	}
}

// TestWriteRules 验证对齐、写指针顺序、容量、跨区边界规则。
func TestWriteRules(t *testing.T) {
	aud, _ := newAudited(t, testCfg())
	const z = 1
	// 非整单位写。
	if err := aud.Write(z, 0, make([]byte, 100)); !errors.Is(err, disk.ErrUnalignedWrite) {
		t.Fatalf("非对齐写应报 ErrUnalignedWrite，得到 %v", err)
	}
	// 不从写指针起写。
	if err := aud.Write(z, 512, make([]byte, 256)); !errors.Is(err, disk.ErrInvalidWritePointer) {
		t.Fatalf("非顺序写应报 ErrInvalidWritePointer，得到 %v", err)
	}
	// 正常写到容量边界：容量 3584 = 14*256。
	for i := 0; i < 14; i++ {
		off := int64(i * 256)
		if err := aud.Write(z, off, make([]byte, 256)); err != nil {
			t.Fatalf("第 %d 次写失败: %v", i, err)
		}
	}
	if got := aud.Report()[z].State; got != disk.StFull {
		t.Fatalf("写到容量应 FULL，得到 %s", got.Name())
	}
	// 容量之外、地址范围之内的 LBA 永远不可写。
	if err := aud.Reset(z); err != nil {
		t.Fatal(err)
	}
	big := make([]byte, 4096) // 等于整个地址范围，超过容量
	if err := aud.Write(z, 0, big); !errors.Is(err, disk.ErrBeyondCapacity) {
		t.Fatalf("超容量写应报 ErrBeyondCapacity，得到 %v", err)
	}
}

// TestResourceLimits 验证打开/激活上限：超打开上限且无隐式区可关时报错。
func TestResourceLimits(t *testing.T) {
	cfg := testCfg()
	cfg.MaxOpen, cfg.MaxActive = 1, 2
	aud, _ := newAudited(t, cfg)
	// 显式打开区域 1。
	if err := aud.Open(1); err != nil {
		t.Fatal(err)
	}
	// 区域 2 显式打开应失败（显式区不能被设备自动关闭）。
	if err := aud.Open(2); !errors.Is(err, disk.ErrInsufficientResources) {
		t.Fatalf("超打开上限应报资源不足，得到 %v", err)
	}
	// 隐式写区域 2：设备自动关闭受害者？区域 1 是显式的，不能关，仍应失败。
	if err := aud.Write(2, 0, make([]byte, 256)); !errors.Is(err, disk.ErrInsufficientResources) {
		t.Fatalf("无隐式受害者时应报资源不足，得到 %v", err)
	}
	// 改成隐式打开区域 1（先 reset 再写），区域 2 就能靠自动关闭成功。
	if err := aud.Reset(1); err != nil {
		t.Fatal(err)
	}
	if err := aud.Write(1, 0, make([]byte, 256)); err != nil {
		t.Fatal(err)
	}
	if err := aud.Write(2, 0, make([]byte, 256)); err != nil {
		t.Fatalf("设备应自动关闭隐式区腾资源，得到 %v", err)
	}
	if got := aud.Report()[1].State; got != disk.StClosed {
		t.Fatalf("区域1应被自动关闭，得到 %s", got.Name())
	}
	if mm := aud.Mismatches(); len(mm) != 0 {
		t.Fatalf("参照审计发现 %d 处分歧: %+v", len(mm), mm)
	}
}

// TestUnwrittenRead 验证 URSWRZ 两种未写位置读语义。
func TestUnwrittenRead(t *testing.T) {
	cfg := testCfg()
	cfg.URSWRZ = false
	aud, _ := newAudited(t, cfg)
	if _, err := aud.Read(1, 0, 256); !errors.Is(err, disk.ErrReadInvalidData) {
		t.Fatalf("URSWRZ=0 读未写位置应报错，得到 %v", err)
	}
	cfg.URSWRZ = true
	aud2, _ := newAudited(t, cfg)
	b, err := aud2.Read(1, 0, 256)
	if err != nil {
		t.Fatalf("URSWRZ=1 读未写位置应返回初始化模式，得到 %v", err)
	}
	for i, x := range b {
		if x != 0 {
			t.Fatalf("初始化模式应为全零，字节 %d = %d", i, x)
		}
	}
}

// TestAuditZeroMismatch 跑一串混合命令，要求参照审计零分歧。
func TestAuditZeroMismatch(t *testing.T) {
	aud, _ := newAudited(t, testCfg())
	zones := []int{1, 2, 3, 4}
	for round := 0; round < 6; round++ {
		for _, z := range zones {
			st := aud.Report()[z].State
			switch st {
			case disk.StEmpty:
				_ = aud.Write(z, 0, make([]byte, 256))
				_ = aud.Close(z)
			case disk.StClosed:
				_ = aud.Open(z)
			case disk.StExpOpen, disk.StImpOpen:
				_ = aud.Finish(z)
			case disk.StFull:
				_ = aud.Reset(z)
			}
		}
	}
	if mm := aud.Mismatches(); len(mm) != 0 {
		t.Fatalf("参照审计发现 %d 处分歧: %+v", len(mm), mm[:min(3, len(mm))])
	}
	if r := aud.Reconcile(); len(r) != 0 {
		t.Fatalf("全量对账发现 %d 处分歧: %+v", len(r), r)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
