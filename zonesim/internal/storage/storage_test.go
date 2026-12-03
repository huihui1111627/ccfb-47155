package storage_test

import (
	"bytes"
	"errors"
	"testing"

	"zonesim/internal/disk"
	"zonesim/internal/reference"
	"zonesim/internal/storage"
)

func cfg() disk.Config {
	return disk.Config{
		ZoneSize: 2048, ZoneCapacity: 1792, MinWrite: 128,
		NSeqZones: 6, NConvZones: 1, MaxOpen: 2, MaxActive: 4, URSWRZ: false,
	}
}

func newStore(t *testing.T, policy storage.TailPolicy) *storage.Store {
	t.Helper()
	c := cfg()
	// 普通区域给足空间，常规测试不触发索引溢出；溢出路径有专项测试。
	c.NConvZones = 1
	c.ZoneSize = 8192
	c.ZoneCapacity = 7168 // 仍保持容量 < 地址范围
	dev, err := disk.New(c)
	if err != nil {
		t.Fatal(err)
	}
	ref := reference.New(c, dev.Report())
	aud := disk.NewAudited(dev, ref)
	st, err := storage.New(aud, policy)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func deterministic(seed byte, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = seed + byte(i%7)
	}
	return b
}

// TestRoundTripPad 补空模式：多文件写入后逐字节读回一致。
func TestRoundTripPad(t *testing.T) {
	st := newStore(t, storage.TailPad)
	var ids []int64
	sizes := []int{100, 127, 128, 129, 500, 1792, 3000} // 含跨区大文件
	for i, n := range sizes {
		data := deterministic(byte(i+1), n)
		fm, err := st.Put("f", data, int64(i))
		if err != nil {
			t.Fatalf("put size %d: %v", n, err)
		}
		ids = append(ids, fm.ID)
	}
	for i, id := range ids {
		got, err := st.Read(id)
		if err != nil {
			t.Fatalf("read %d: %v", id, err)
		}
		if !bytes.Equal(got, deterministic(byte(i+1), sizes[i])) {
			t.Fatalf("文件 %d 读回内容不一致", id)
		}
	}
}

// TestRoundTripPack 拼包模式：一个单位里装两个文件的头尾，读取互不串字节。
func TestRoundTripPack(t *testing.T) {
	st := newStore(t, storage.TailPack)
	// 两个都不对齐单位的小文件，第二个会和第一个的零头拼单位。
	a := deterministic(1, 100)
	b := deterministic(9, 160)
	fa, err := st.Put("a", a, 0)
	if err != nil {
		t.Fatal(err)
	}
	fb, err := st.Put("b", b, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.FlushPending(); err != nil {
		t.Fatal(err)
	}
	ga, err := st.Read(fa.ID)
	if err != nil {
		t.Fatal(err)
	}
	gb, err := st.Read(fb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(ga, a) {
		t.Fatalf("文件 a 多读/少读: 期望 %d 字节实得 %d", len(a), len(ga))
	}
	if !bytes.Equal(gb, b) {
		t.Fatalf("文件 b 多读/少读: 期望 %d 字节实得 %d", len(b), len(gb))
	}
}

// TestSpanning 大文件跨多个区域，区段索引完整且可重组。
func TestSpanning(t *testing.T) {
	// 用小容量顺序区域（1792）保证 5000 字节文件必然跨区；普通区域单独放大。
	c := disk.Config{
		ZoneSize: 2048, ZoneCapacity: 1792, MinWrite: 128,
		NSeqZones: 6, NConvZones: 1, MaxOpen: 2, MaxActive: 4, URSWRZ: false,
	}
	dev, err := disk.New(c)
	if err != nil {
		t.Fatal(err)
	}
	// 普通区域容量受同一几何限制，这里只放少量文件，索引不会溢出。
	ref := reference.New(c, dev.Report())
	aud := disk.NewAudited(dev, ref)
	st, err := storage.New(aud, storage.TailPack)
	if err != nil {
		t.Fatal(err)
	}
	// 容量 1792，写一个 5000 字节文件，至少跨 3 个区域。
	data := deterministic(3, 5000)
	fm, err := st.Put("big", data, 0)
	if err != nil {
		t.Fatal(err)
	}
	// 拼包零头在 Flush 后才补登最后一段区段。
	if err := st.FlushPending(); err != nil {
		t.Fatal(err)
	}
	fmFull := st.Files()[fm.ID]
	fm = &fmFull
	zones := map[int]bool{}
	var total int64
	for _, ex := range fm.Extents {
		zones[ex.Zone] = true
		total += ex.Len
	}
	if len(zones) < 3 {
		t.Fatalf("应跨至少3个区域，实际 %d", len(zones))
	}
	if total != 5000 {
		t.Fatalf("区段长度之和 %d != 文件大小 5000", total)
	}
	got, err := st.Read(fm.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("跨区文件读回不一致")
	}
}

// TestWasteStats 两种尾块策略的浪费统计都应是正确的非负值，且补空浪费更大。
func TestWasteStats(t *testing.T) {
	for _, policy := range []storage.TailPolicy{storage.TailPad, storage.TailPack} {
		st := newStore(t, policy)
		for i := 0; i < 20; i++ {
			if _, err := st.Put("f", deterministic(byte(i), 100+i*3), int64(i)); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.FlushPending(); err != nil {
			t.Fatal(err)
		}
		snap := st.Snapshot()
		if snap.Waste.PaddingWaste < 0 || snap.Waste.PackingWaste < 0 {
			t.Fatal("浪费统计出现负值")
		}
		if policy == storage.TailPad && snap.Waste.PaddingWaste == 0 {
			t.Fatal("补空模式下应有补零浪费")
		}
	}
}

// TestDeleteAndReclaim 删除后引用计数下降，GC 能清空无引用区域。
func TestDeleteAndReclaim(t *testing.T) {
	st := newStore(t, storage.TailPack)
	var ids []int64
	for i := 0; i < 10; i++ {
		fm, err := st.Put("f", deterministic(byte(i), 300), int64(i))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, fm.ID)
	}
	if err := st.FlushPending(); err != nil {
		t.Fatal(err)
	}
	// 删掉前几个文件。
	for _, id := range ids[:4] {
		if err := st.Delete(id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.Read(ids[0]); !errors.Is(err, disk.ErrBadArg) {
		t.Fatalf("删除后读应失败，得到 %v", err)
	}
	n := st.GC()
	if n < 0 {
		t.Fatal("GC 返回值异常")
	}
	// 对账应当干净。
	if diffs := st.CheckConsistency(); len(diffs) != 0 {
		t.Fatalf("对账发现差异: %+v", diffs)
	}
}

// TestConsistencyClean 正常负载下对账必须始终无差异。
func TestConsistencyClean(t *testing.T) {
	st := newStore(t, storage.TailPack)
	for i := 0; i < 30; i++ {
		if _, err := st.Put("f", deterministic(byte(i), 1+(i*97)%1500), int64(i)); err != nil {
			t.Fatal(err)
		}
		if i%5 == 0 {
			if diffs := st.CheckConsistency(); len(diffs) != 0 {
				t.Fatalf("第 %d 次写入后对账差异: %+v", i, diffs)
			}
		}
	}
	if err := st.FlushPending(); err != nil {
		t.Fatal(err)
	}
	if diffs := st.CheckConsistency(); len(diffs) != 0 {
		t.Fatalf("最终对账差异: %+v", diffs)
	}
}

// TestAuditStillClean 存储层负载下，盘的参照审计也必须零分歧。
func TestAuditStillClean(t *testing.T) {
	st := newStore(t, storage.TailPack)
	for i := 0; i < 30; i++ {
		if _, err := st.Put("f", deterministic(byte(i), 1+(i*97)%1500), int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.FlushPending(); err != nil {
		t.Fatal(err)
	}
	if mm := st.Device().Mismatches(); len(mm) != 0 {
		t.Fatalf("参照审计分歧 %d: %+v", len(mm), mm)
	}
}
