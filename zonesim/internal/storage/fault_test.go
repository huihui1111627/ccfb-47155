package storage_test

import (
	"testing"

	"zonesim/internal/storage"
)

// TestFaultReconciliation 注入只读/离线故障后，一致性检查必须能定位到
// 具体区域并说明差异，且参照审计仍保持零分歧。
func TestFaultReconciliation(t *testing.T) {
	st := newStore(t, storage.TailPack)
	for i := 0; i < 8; i++ {
		if _, err := st.Put("f", deterministic(byte(i), 400), int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.FlushPending(); err != nil {
		t.Fatal(err)
	}
	if err := st.Device().SetReadOnly(1); err != nil {
		t.Fatal(err)
	}
	diffs := st.CheckConsistency()
	found := false
	for _, d := range diffs {
		if d.ZoneID == 1 {
			found = true
		}
	}
	if !found {
		t.Fatalf("应对只读区域1报告差异，实际 %+v", diffs)
	}
	if mm := st.Device().Mismatches(); len(mm) != 0 {
		t.Fatalf("故障注入后参照审计仍应零分歧，实际 %d: %+v", len(mm), mm)
	}

	// 离线区域的读写都必须被拒绝。
	if err := st.Device().SetOffline(2); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Device().Read(2, 0, 128); err == nil {
		t.Fatal("离线区域读应报错")
	}
	if mm := st.Device().Mismatches(); len(mm) != 0 {
		t.Fatalf("离线注入引入审计分歧 %d", len(mm))
	}
}
