// Command zonesim 是分区顺序写硬盘模拟器的入口。
//
//	go run ./cmd/zonesim selftest          # 固定种子一个月模拟 + 全量对照报告
//	go run ./cmd/zonesim web :8080         # 启动网页（默认 :8080）
//	go run ./cmd/zonesim web :8080 pack    # 网页用拼包尾块策略（默认补空）
package main

import (
	"fmt"
	"net/http"
	"os"

	"zonesim/internal/selftest"
	"zonesim/internal/simulator"
	"zonesim/internal/storage"
	"zonesim/internal/web"
)

const fixedSeed = 20261204

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "selftest":
		runSelfTest()
	case "web":
		runWeb(os.Args[2:])
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "用法: zonesim [selftest|web [监听地址] [pad|pack]]")
}

func runSelfTest() {
	// 同一个固定种子、两种尾块策略各跑一遍，便于横向比较空间浪费。
	for _, policy := range []storage.TailPolicy{storage.TailPad, storage.TailPack} {
		_, rep, err := selftest.Run(fixedSeed, policy)
		if err != nil {
			fmt.Fprintf(os.Stderr, "自测失败(%s): %v\n", policy.Name(), err)
			os.Exit(1)
		}
		fmt.Println(selftest.RenderText(rep))
	}
}

func runWeb(args []string) {
	addr := ":8080"
	policy := storage.TailPad
	for _, a := range args {
		switch a {
		case "pad":
			policy = storage.TailPad
		case "pack":
			policy = storage.TailPack
		default:
			addr = a
		}
	}
	cfg := simulator.DefaultConfig(fixedSeed, policy)
	srv := web.NewServer(cfg)
	fmt.Printf("网页模拟器监听 http://localhost%s （尾块策略 %s，种子 %d）\n",
		addr, policy.Name(), fixedSeed)
	if err := http.ListenAndServe(addr, srv.Routes()); err != nil {
		fmt.Fprintln(os.Stderr, "网页服务退出:", err)
		os.Exit(1)
	}
}
