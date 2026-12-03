// Package storage 在分区顺序写硬盘之上实现档案扫描件存储层。
// 负责：扫描件按最小写入单位拼放、大文件跨区、写资源上限的主动管理、
// 删除空间回收、普通区域上的索引持久化，以及索引与盘实际状态的对账。
package storage

import (
	"errors"
	"time"
)

// TailPolicy 处理“扫描件结尾不满一个最小写入单位”的策略。
type TailPolicy int

const (
	// TailPad 补空：每个文件单独补齐到写入单位，文件之间不共用单位。
	TailPad TailPolicy = iota
	// TailPack 拼包：尾部零头缓存在存储层，与下一张扫描件的开头拼在
	// 同一个写入单位里，靠索引里的精确偏移切分，读取时互不多读少读。
	TailPack
)

func (p TailPolicy) Name() string {
	if p == TailPad {
		return "PAD(补空)"
	}
	return "PACK(拼包)"
}

// Extent 是一个扫描件在盘上的一段连续字节，len 为精确逻辑长度
// （可以小于最小写入单位，因为一个单位里可能装着两个文件的头和尾）。
type Extent struct {
	Zone int   `json:"z"`
	Off  int64 `json:"o"`
	Len  int64 `json:"l"`
}

// FileMeta 是一张扫描件的磁盘索引记录。JSON 用短字段名并只保留
// 重组数据所必需的字段（ID/大小/区段）。文件名、完整 SHA256、创建时间
// 属于运行期信息，只保存在内存的 runtime 表里、不进持久索引。
type FileMeta struct {
	ID      int64    `json:"i"`
	Size    int64    `json:"s"` // 逻辑字节数
	Extents []Extent `json:"e"`
}

// fileRuntime 是内存里附带的运行期字段（不持久化）。
type fileRuntime struct {
	Name      string
	SHA256    string
	CreatedAt int64
}

// ZoneUsage 是索引视角下一个顺序区域的占用账。
type ZoneUsage struct {
	ZoneID    int   `json:"z"`
	Used      int64 `json:"u"` // 已写逻辑字节（按容量口径，不含地址范围尾部）
	LiveBytes int64 `json:"v"` // 仍被未删除文件引用的字节
	Refs      int   `json:"r"` // 存活文件引用计数
	IndexOnly bool  `json:"x"` // 该区域被用作索引溢出段
}

// ErrIndexTooLarge 表示索引压缩后仍超过普通区域容量，需要溢出处理。
var ErrIndexTooLarge = errors.New("index snapshot larger than conventional zone capacity")

// WasteStats 两种尾块策略的空间浪费统计（字节）。
type WasteStats struct {
	// 补空策略下，所有存活文件各自补齐到写入单位所补的零字节总和。
	PaddingWaste int64 `json:"paddingWaste"`
	// 拼包策略下，已落盘单位中不属于任何存活文件的字节
	// （主要是被删文件留在单位里的零头，区域清空后随之回收）。
	PackingWaste int64 `json:"packingWaste"`
	// 几何浪费：各非空顺序区域容量内放不下一个完整写入单位的尾部。
	CapacityTailWaste int64 `json:"capacityTailWaste"`
	// 待回收：被删文件仍占着盘、要等区域清空才能复用的字节。
	DeadBytes int64 `json:"deadBytes"`
	// 尚未落盘的拼包零头（小于一个写入单位）。
	PendingBytes int64 `json:"pendingBytes"`
}

// Snapshot 是给网页/报告用的存储层只读快照。
type Snapshot struct {
	TailPolicy      string             `json:"tailPolicy"`
	LiveFiles       int                `json:"liveFiles"`
	TotalFiles      int                `json:"totalFiles"`
	LiveBytes       int64              `json:"liveBytes"`
	SeqUsedBytes    int64              `json:"seqUsedBytes"` // 顺序区域已写字节（按容量口径）
	SeqCapacity     int64              `json:"seqCapacity"`
	ConvUsedBytes   int64              `json:"convUsedBytes"`
	ConvCapacity    int64              `json:"convCapacity"`
	IndexSpilled    bool               `json:"indexSpilled"`
	IndexSnapshotSz int                `json:"indexSnapshotBytes"`
	Waste           WasteStats         `json:"waste"`
	Zones           []ZoneUsage        `json:"zones"`
	Files           map[int64]FileMeta `json:"files"`
	GeneratedAt     time.Time          `json:"generatedAt"`
}
