// Package web 提供模拟器的网页界面与 JSON API。
package web

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"strconv"
	"sync"

	"zonesim/internal/selftest"
	"zonesim/internal/simulator"
	"zonesim/internal/storage"
)

//go:embed static/*
var staticFS embed.FS

// Server 持有一次模拟的全部状态并提供 HTTP 接口。
type Server struct {
	mu  sync.Mutex
	sim *simulator.Simulation
	cfg simulator.Config

	runMu    sync.Mutex
	running  bool
	finished bool
	runErr   error
	report   *selftest.Report
}

func NewServer(cfg simulator.Config) *Server {
	return &Server{cfg: cfg}
}

// ZoneView 是网页上一个区域的完整视图。
type ZoneView struct {
	ID        int             `json:"id"`
	Type      string          `json:"type"`
	State     string          `json:"state"`
	StateCN   string          `json:"stateCN"`
	Start     int64           `json:"start"`
	Length    int64           `json:"length"`
	Capacity  int64           `json:"capacity"`
	WP        int64           `json:"wp"`
	WPValid   bool            `json:"wpValid"`
	UsedPct   float64         `json:"usedPct"`
	CapTail   int64           `json:"capTail"`
	Files     []FilePlacement `json:"files"`
	LiveBytes int64           `json:"liveBytes"`
	IndexOnly bool            `json:"indexOnly"`
}

// FilePlacement 是某张扫描件在这个区域里的一段。
type FilePlacement struct {
	FileID int64  `json:"fileId"`
	Name   string `json:"name"`
	Off    int64  `json:"off"`
	Len    int64  `json:"len"`
}

// StateResp 是 /api/state 的完整响应。
type StateResp struct {
	Running     bool               `json:"running"`
	Finished    bool               `json:"finished"`
	RunError    string             `json:"runError,omitempty"`
	Progress    int                `json:"progress"`
	TotalEvents int                `json:"totalEvents"`
	VirtualSec  int64              `json:"virtualSec"`
	Open        int                `json:"open"`
	Active      int                `json:"active"`
	MaxOpen     int                `json:"maxOpen"`
	MaxActive   int                `json:"maxActive"`
	Zones       []ZoneView         `json:"zones"`
	Samples     []simulator.Sample `json:"samples"`
	Snapshot    storage.Snapshot   `json:"snapshot"`
	Diffs       []storage.ZoneDiff `json:"diffs"`
	Report      *selftest.Report   `json:"report,omitempty"`
	Config      simulator.Config   `json:"config"`
}

func (s *Server) ensureSim() error {
	if s.sim != nil {
		return nil
	}
	sim, err := simulator.Build(s.cfg)
	if err != nil {
		return err
	}
	s.sim = sim
	return nil
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if err := s.ensureSim(); err != nil {
		s.mu.Unlock()
		http.Error(w, err.Error(), 500)
		return
	}
	sim := s.sim
	running, finished, report, runErr := s.running, s.finished, s.report, s.runErr
	cfg := s.cfg
	s.mu.Unlock()

	resp := StateResp{
		Running: running, Finished: finished,
		MaxOpen: cfg.MaxOpen, MaxActive: cfg.MaxActive,
		Samples: sim.Samples(), Snapshot: sim.Store().Snapshot(),
		Config: cfg, Report: report, Diffs: sim.Store().CheckConsistency(),
	}
	if runErr != nil {
		resp.RunError = runErr.Error()
	}
	done, total := sim.Progress()
	resp.Progress, resp.TotalEvents, resp.VirtualSec = done, total, sim.VirtualSec()
	open, active := sim.Device().Counts()
	resp.Open, resp.Active = open, active

	files := sim.Store().Files()
	place := map[int][]FilePlacement{}
	for id, fm := range files {
		name := fmt.Sprintf("scan_%06d", id)
		if rt, ok := sim.Store().Runtime(id); ok && rt.Name != "" {
			name = rt.Name
		}
		for _, ex := range fm.Extents {
			place[ex.Zone] = append(place[ex.Zone], FilePlacement{
				FileID: id, Name: name, Off: ex.Off, Len: ex.Len,
			})
		}
	}
	usageByID := map[int]storage.ZoneUsage{}
	for _, zu := range resp.Snapshot.Zones {
		usageByID[zu.ZoneID] = zu
	}
	for _, z := range sim.Device().Report() {
		zv := ZoneView{
			ID: z.ID, Type: z.Type.Name(), State: z.State.Name(), StateCN: z.State.CN(),
			Start: z.Start, Length: z.Length, Capacity: z.Capacity,
			WP: z.WP, WPValid: z.WPValid, CapTail: z.Length - z.Capacity,
			Files: place[z.ID],
		}
		if z.Capacity > 0 {
			zv.UsedPct = float64(z.WP) / float64(z.Capacity) * 100
		}
		if zu, ok := usageByID[z.ID]; ok {
			zv.LiveBytes = zu.LiveBytes
			zv.IndexOnly = zu.IndexOnly
		}
		resp.Zones = append(resp.Zones, zv)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleRun(w http.ResponseWriter, r *http.Request) {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		http.Error(w, "模拟已在运行", http.StatusConflict)
		return
	}
	if err := s.ensureSim(); err != nil {
		s.mu.Unlock()
		http.Error(w, err.Error(), 500)
		return
	}
	sim := s.sim
	s.running, s.finished, s.runErr = true, false, nil
	cfg := s.cfg
	s.mu.Unlock()

	go func() {
		err := sim.Run()
		var rep *selftest.Report
		if err == nil {
			rep, err = selftest.RunOn(sim, cfg)
		}
		s.mu.Lock()
		s.running, s.finished, s.runErr, s.report = false, true, err, rep
		s.mu.Unlock()
	}()
	w.WriteHeader(http.StatusAccepted)
	fmt.Fprintln(w, `{"started":true}`)
}

func (s *Server) handleReset(w http.ResponseWriter, r *http.Request) {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	s.mu.Lock()
	sim, err := simulator.Build(s.cfg)
	if err != nil {
		s.mu.Unlock()
		http.Error(w, err.Error(), 500)
		return
	}
	s.sim, s.running, s.finished, s.runErr, s.report = sim, false, false, nil, nil
	s.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

// handleFault 对指定顺序区域注入只读/离线故障（演示状态机与对账）。
// POST /api/fault?zone=3&kind=readonly|offline
func (s *Server) handleFault(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "仅支持 POST", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	zone, kind := q.Get("zone"), q.Get("kind")
	zid, err := strconv.Atoi(zone)
	if err != nil {
		http.Error(w, "zone 参数非法", 400)
		return
	}
	s.mu.Lock()
	if err := s.ensureSim(); err != nil {
		s.mu.Unlock()
		http.Error(w, err.Error(), 500)
		return
	}
	sim := s.sim
	s.mu.Unlock()
	switch kind {
	case "readonly":
		err = sim.Device().SetReadOnly(zid)
	case "offline":
		err = sim.Device().SetOffline(zid)
	default:
		http.Error(w, "kind 必须是 readonly 或 offline", 400)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	w.WriteHeader(http.StatusOK)
}

// Routes 注册路由。
func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/state", s.handleState)
	mux.HandleFunc("/api/run", s.handleRun)
	mux.HandleFunc("/api/reset", s.handleReset)
	mux.HandleFunc("/api/fault", s.handleFault)
	sub, _ := fs.Sub(staticFS, "static")
	mux.Handle("/", http.FileServer(http.FS(sub)))
	return mux
}
