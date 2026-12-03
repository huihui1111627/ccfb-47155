package storage_test

import (
	"bytes"
	"testing"

	"zonesim/internal/disk"
	"zonesim/internal/reference"
	"zonesim/internal/storage"
)

// TestIndexOverflow 普通区域放不下索引时，快照溢出到预留顺序区域，
// 存储仍能正确写入并读回。
func TestIndexOverflow(t *testing.T) {
	// 极小普通区域：头部 4*128=512，A/B 两槽各只剩 (1024-512)/2=256B，
	// 几乎任何索引快照都放不进槽，强制走顺序区域溢出（含跨区分片）。
	c := disk.Config{
		ZoneSize: 4096, ZoneCapacity: 1024, MinWrite: 128,
		NSeqZones: 16, NConvZones: 1, MaxOpen: 2, MaxActive: 5, URSWRZ: false,
	}
	dev, err := disk.New(c)
	if err != nil {
		t.Fatal(err)
	}
	ref := reference.New(c, dev.Report())
	aud := disk.NewAudited(dev, ref)
	st, err := storage.New(aud, storage.TailPack)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	want := map[int64][]byte{}
	for i := 0; i < 25; i++ {
		data := deterministic(byte(i), 200+i*7)
		fm, err := st.Put("f", data, int64(i))
		if err != nil {
			t.Fatalf("put %d: %v", i, err)
		}
		ids = append(ids, fm.ID)
		want[fm.ID] = data
	}
	if err := st.FlushPending(); err != nil {
		t.Fatal(err)
	}
	snap := st.Snapshot()
	if !snap.IndexSpilled {
		t.Fatalf("小普通区域应触发索引溢出，snap=%+v", snap)
	}
	for _, id := range ids {
		got, err := st.Read(id)
		if err != nil {
			t.Fatalf("read %d: %v", id, err)
		}
		if !bytes.Equal(got, want[id]) {
			t.Fatalf("溢出模式下文件 %d 读回不一致", id)
		}
	}
	if mm := aud.Mismatches(); len(mm) != 0 {
		t.Fatalf("参照审计分歧: %+v", mm)
	}
}

// TestIndexReload 模拟重启：用同一台盘重建存储层并 Load，文件仍可读回。
func TestIndexReload(t *testing.T) {
	st := newStore(t, storage.TailPack)
	want := map[int64][]byte{}
	for i := 0; i < 15; i++ {
		data := deterministic(byte(i), 150+i*11)
		fm, err := st.Put("f", data, int64(i))
		if err != nil {
			t.Fatal(err)
		}
		want[fm.ID] = data
	}
	if err := st.FlushPending(); err != nil {
		t.Fatal(err)
	}
	aud := st.Device()
	// 用同一块盘新建存储层并恢复索引。
	st2, err := storage.New(aud, storage.TailPack)
	if err != nil {
		t.Fatal(err)
	}
	if err := st2.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	for id, data := range want {
		got, err := st2.Read(id)
		if err != nil {
			t.Fatalf("恢复后读 %d: %v", id, err)
		}
		if !bytes.Equal(got, data) {
			t.Fatalf("恢复后文件 %d 内容不一致", id)
		}
	}
}
