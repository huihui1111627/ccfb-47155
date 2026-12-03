package simulator

import (
	"zonesim/internal/disk"
	"zonesim/internal/reference"
)

// refAdapter 把 *reference.Model 适配成 disk.Reference 接口。
// 两个包的 Expect 是同一类型（reference 直接复用 disk.Expect），
// 这里只做一层薄封装以便 simulator 不直接依赖具体构造细节。
type refAdapter struct {
	m *reference.Model
}

func newReferenceFor(cfg disk.Config, report []disk.ZoneInfo) disk.Reference {
	return &refAdapter{m: reference.New(cfg, report)}
}

func (a *refAdapter) Open(id, lruID int) disk.Expect { return a.m.Open(id, lruID) }
func (a *refAdapter) Close(id int) disk.Expect       { return a.m.Close(id) }
func (a *refAdapter) Finish(id, lruID int) disk.Expect {
	return a.m.Finish(id, lruID)
}
func (a *refAdapter) Reset(id int) disk.Expect       { return a.m.Reset(id) }
func (a *refAdapter) SetReadOnly(id int) disk.Expect { return a.m.SetReadOnly(id) }
func (a *refAdapter) SetOffline(id int) disk.Expect  { return a.m.SetOffline(id) }
func (a *refAdapter) Write(id int, off int64, n int, lruID int) disk.Expect {
	return a.m.Write(id, off, n, lruID)
}
func (a *refAdapter) Read(id int, off, n int64) disk.Expect {
	return a.m.Read(id, off, n)
}
func (a *refAdapter) Snapshot() map[int]disk.Expect { return a.m.Snapshot() }
