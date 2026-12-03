package disk_test

import (
	"errors"
	"testing"

	"zonesim/internal/disk"
	"zonesim/internal/reference"
)

// TestImplicitAutoClose 验证 MaxOpen 满时设备自动关闭 LRU 隐式打开区域，
// 以及显式打开占满后新的显式打开被规范拒绝。
func TestImplicitAutoClose(t *testing.T) {
	c := disk.Config{
		ZoneSize: 4096, ZoneCapacity: 3584, MinWrite: 256,
		NSeqZones: 8, NConvZones: 1, MaxOpen: 2, MaxActive: 6,
	}
	dev, err := disk.New(c)
	if err != nil {
		t.Fatal(err)
	}
	aud := disk.NewAudited(dev, reference.New(c, dev.Report()))

	if err := aud.Write(1, 0, make([]byte, 256)); err != nil {
		t.Fatal(err)
	}
	if err := aud.Write(2, 0, make([]byte, 256)); err != nil {
		t.Fatal(err)
	}
	// 第三个隐式写：设备应自动关闭一个隐式区腾资源。
	if err := aud.Write(3, 0, make([]byte, 256)); err != nil {
		t.Fatalf("设备应自动关闭隐式区而不是报错，得到 %v", err)
	}
	if aud.Stats().ImplicitCloses < 1 {
		t.Fatalf("应至少自动关闭 1 个隐式区，实际 %d", aud.Stats().ImplicitCloses)
	}
	states := map[int]disk.State{}
	for _, z := range aud.Report() {
		states[z.ID] = z.State
	}
	if states[1] != disk.StClosed {
		t.Fatalf("最久未用的区域1应被自动关闭，得到 %s", states[1].Name())
	}
	if states[2] != disk.StImpOpen || states[3] != disk.StImpOpen {
		t.Fatalf("区域2、3应保持隐式打开，得到 %s/%s", states[2].Name(), states[3].Name())
	}

	// 清空后显式打开占满 MaxOpen，第三个显式打开必须被拒绝。
	for _, id := range []int{1, 2, 3} {
		if err := aud.Reset(id); err != nil {
			t.Fatal(err)
		}
	}
	if err := aud.Open(1); err != nil {
		t.Fatal(err)
	}
	if err := aud.Open(2); err != nil {
		t.Fatal(err)
	}
	if err := aud.Open(3); !errors.Is(err, disk.ErrInsufficientResources) {
		t.Fatalf("显式打开超限应报资源不足，得到 %v", err)
	}
	if mm := aud.Mismatches(); len(mm) != 0 {
		t.Fatalf("参照审计分歧 %d: %+v", len(mm), mm)
	}
}

// TestActiveLimit 验证 MaxActive 满且无可腾挪区域时，写入新区被拒绝。
func TestActiveLimit(t *testing.T) {
	c := disk.Config{
		ZoneSize: 4096, ZoneCapacity: 3584, MinWrite: 256,
		NSeqZones: 8, NConvZones: 1, MaxOpen: 2, MaxActive: 2,
	}
	dev, err := disk.New(c)
	if err != nil {
		t.Fatal(err)
	}
	aud := disk.NewAudited(dev, reference.New(c, dev.Report()))
	// 让区域1、2 都写过数据并显式打开（占满 open 与 active）。
	if err := aud.Write(1, 0, make([]byte, 256)); err != nil {
		t.Fatal(err)
	}
	if err := aud.Open(1); err != nil {
		t.Fatal(err)
	}
	if err := aud.Write(2, 0, make([]byte, 256)); err != nil {
		t.Fatal(err)
	}
	if err := aud.Open(2); err != nil {
		t.Fatal(err)
	}
	// 关闭区域1（写指针非零，故进入 CLOSED，仍计入 active）。
	if err := aud.Close(1); err != nil {
		t.Fatal(err)
	}
	// 此时 active=2（区域1 CLOSED + 区域2 EXP_OPEN），写新区需新激活，应拒绝。
	if err := aud.Write(3, 0, make([]byte, 256)); !errors.Is(err, disk.ErrInsufficientResources) {
		t.Fatalf("激活超限时写新区应报资源不足，得到 %v", err)
	}
	if mm := aud.Mismatches(); len(mm) != 0 {
		t.Fatalf("参照审计分歧 %d: %+v", len(mm), mm)
	}
}
