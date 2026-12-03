// Package disk 实现分区顺序写硬盘（host-managed zoned block device）的模拟器，
// 行为依据 T10/BSR INCITS 550 (ZBC-2) 第 4.4.3 节“Zone Condition state machine”。
package disk

import "errors"

// State 是区域状态，编号与 ZBC/ZAC 标准的 ZC1..ZC7 对应。
type State int

const (
	StNotWP    State = 0 // 普通区域，无写指针（NOT_WP）
	StEmpty    State = 1 // ZC1 空
	StImpOpen  State = 2 // ZC2 隐式打开
	StExpOpen  State = 3 // ZC3 显式打开
	StClosed   State = 4 // ZC4 关闭
	StFull     State = 5 // ZC5 写满/封口
	StReadOnly State = 6 // ZC6 只读
	StOffline  State = 7 // ZC7 离线
)

// Name 返回英文标识。
func (s State) Name() string {
	switch s {
	case StNotWP:
		return "NOT_WP"
	case StEmpty:
		return "EMPTY"
	case StImpOpen:
		return "IMPLICIT_OPEN"
	case StExpOpen:
		return "EXPLICIT_OPEN"
	case StClosed:
		return "CLOSED"
	case StFull:
		return "FULL"
	case StReadOnly:
		return "READ_ONLY"
	case StOffline:
		return "OFFLINE"
	}
	return "UNKNOWN"
}

// CN 返回中文名称，供网页与报告使用。
func (s State) CN() string {
	switch s {
	case StNotWP:
		return "普通区域"
	case StEmpty:
		return "空"
	case StImpOpen:
		return "隐式打开"
	case StExpOpen:
		return "显式打开"
	case StClosed:
		return "关闭"
	case StFull:
		return "写满"
	case StReadOnly:
		return "只读"
	case StOffline:
		return "离线"
	}
	return "未知"
}

// ZoneType 区域类型。
type ZoneType int

const (
	ZoneConv ZoneType = 1 // 普通区域：可随机写，无写指针
	ZoneSWR  ZoneType = 2 // 顺序写必需区域
)

func (t ZoneType) Name() string {
	if t == ZoneConv {
		return "CONVENTIONAL"
	}
	return "SEQUENTIAL_WRITE_REQUIRED"
}

// Config 描述一块模拟盘的几何参数与资源上限。
type Config struct {
	ZoneSize     int64 // 每个区域占据的地址范围（字节）
	ZoneCapacity int64 // 顺序区域真正可写的容量（字节），必须 < ZoneSize
	MinWrite     int   // 最小写入单位，所有写长度必须是它的整数倍
	NSeqZones    int   // 顺序写必需区域数量
	NConvZones   int   // 普通区域数量（可随机写，容量有限）
	MaxOpen      int   // 同时处于打开（隐式+显式）状态的区域上限
	MaxActive    int   // 同时处于打开+关闭状态的区域上限
	URSWRZ       bool  // true=读未写位置返回全零初始化模式；false=读未写位置报错
}

// ZoneInfo 是 REPORT ZONES 的一条区域描述符。
type ZoneInfo struct {
	ID       int      `json:"id"`
	Type     ZoneType `json:"type"`
	Start    int64    `json:"start"`    // 区域起始字节地址
	Length   int64    `json:"length"`   // 地址范围大小
	Capacity int64    `json:"capacity"` // 可用容量
	WP       int64    `json:"wp"`       // 写指针（相对区域起点的字节偏移）
	WPValid  bool     `json:"wpValid"`  // 标准规定 FULL/RO/OFF 下写指针无效
	State    State    `json:"state"`
}

// Stats 是盘的累计计数器。
type Stats struct {
	CommandsTotal    int64 `json:"commandsTotal"`
	CommandsRejected int64 `json:"commandsRejected"`
	BytesWritten     int64 `json:"bytesWritten"`
	ImplicitCloses   int64 `json:"implicitCloses"` // 设备为腾出打开资源而自动关闭区域的次数
}

// 规范定义的错误。存储层与参照模型都用 errors.Is 判定错误类别。
var (
	// ErrInsufficientResources 打开/激活区域时超过 MaxOpen 或 MaxActive。
	ErrInsufficientResources = errors.New("insufficient zone resources")
	// ErrUnalignedWrite 写长度不是最小写入单位整数倍，或起始位置不对齐写指针。
	ErrUnalignedWrite = errors.New("unaligned write command")
	// ErrWriteBoundary 一次写跨越了区域边界。
	ErrWriteBoundary = errors.New("write boundary violation")
	// ErrReadOnly 对只读区域发写或管理命令。
	ErrReadOnly = errors.New("zone is read only")
	// ErrOffline 对离线区域发读写或管理命令。
	ErrOffline = errors.New("zone is offline")
	// ErrFull 对写满的顺序区域发写。
	ErrFull = errors.New("zone is full")
	// ErrInvalidWritePointer 写起始 LBA 不等于写指针（非顺序写）。
	ErrInvalidWritePointer = errors.New("write pointer mismatch (non-sequential write)")
	// ErrReadInvalidData URSWRZ=0 时读到写指针之后尚未写过的位置。
	ErrReadInvalidData = errors.New("attempt to read invalid (unwritten) data")
	// ErrBeyondCapacity 访问区域容量之外、地址范围之内的 LBA。
	ErrBeyondCapacity = errors.New("lba beyond zone capacity")
	// ErrBadZone 区域号不存在或类型不对。
	ErrBadZone = errors.New("invalid zone")
	// ErrBadArg 其它非法参数。
	ErrBadArg = errors.New("invalid argument")
)

// Classify 把包装过的错误归一到上述哨兵错误，便于参照模型对照。
func Classify(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrInsufficientResources):
		return ErrInsufficientResources
	case errors.Is(err, ErrUnalignedWrite):
		return ErrUnalignedWrite
	case errors.Is(err, ErrWriteBoundary):
		return ErrWriteBoundary
	case errors.Is(err, ErrReadOnly):
		return ErrReadOnly
	case errors.Is(err, ErrOffline):
		return ErrOffline
	case errors.Is(err, ErrFull):
		return ErrFull
	case errors.Is(err, ErrInvalidWritePointer):
		return ErrInvalidWritePointer
	case errors.Is(err, ErrReadInvalidData):
		return ErrReadInvalidData
	case errors.Is(err, ErrBeyondCapacity):
		return ErrBeyondCapacity
	case errors.Is(err, ErrBadZone):
		return ErrBadZone
	default:
		return err
	}
}
