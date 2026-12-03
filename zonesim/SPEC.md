# 规范对照说明（ZBC-2 Zone Condition State Machine）

本文件说明模拟器与 T10/BSR INCITS 550《Zoned Block Commands - 2 (ZBC-2)》
的对应关系。磁盘代码在 `internal/disk`，独立参照模型在 `internal/reference`，
逐条对照逻辑在 `internal/disk/audited.go`。

## 1. 状态编号

| 内部常量 | ZBC 状态 | 含义 | 写指针 |
|---|---|---|---|
| `StEmpty` (1) | ZC1 Empty | 空 | 有效，指向区域起点 |
| `StImpOpen` (2) | ZC2 Implicit Open | 隐式打开（写出来的） | 有效 |
| `StExpOpen` (3) | ZC3 Explicit Open | 显式打开（OPEN 命令） | 有效 |
| `StClosed` (4) | ZC4 Closed | 关闭（部分写过、释放了打开资源） | 有效 |
| `StFull` (5) | ZC5 Full | 写满/封口 | 无效 |
| `StReadOnly` (6) | ZC6 Read Only | 只读（故障态） | 无效 |
| `StOffline` (7) | ZC7 Offline | 离线（终态） | 无效 |
| `StNotWP` (0) | NOT_WP | 普通区域，无写指针、可随机写 | — |

## 2. 命令 × 状态结果表

符号：`OK` 生效并迁移；`NOOP` 无操作不报错；`ERR` 拒绝。

### OPEN ZONE（表 17，4.4.3.2.2）

| 起始态 | 结果 | 终止态 |
|---|---|---|
| EMPTY | OK（需资源） | EXPLICIT_OPEN |
| IMPLICIT_OPEN | OK（不新增资源） | EXPLICIT_OPEN |
| EXPLICIT_OPEN | NOOP | EXPLICIT_OPEN |
| CLOSED | OK（需资源） | EXPLICIT_OPEN |
| FULL | NOOP | FULL |
| READ_ONLY | ERR `ZONE IS READ ONLY` | READ_ONLY |
| OFFLINE | ERR `ZONE IS OFFLINE` | OFFLINE |

### CLOSE ZONE（表 15，4.4.3.2.3）

| 起始态 | 结果 | 终止态 |
|---|---|---|
| EMPTY | NOOP | EMPTY |
| IMPLICIT_OPEN / EXPLICIT_OPEN | OK | WP=0 → EMPTY；否则 CLOSED |
| CLOSED | NOOP | CLOSED |
| FULL | NOOP | FULL |
| READ_ONLY | ERR `ZONE IS READ ONLY` | — |
| OFFLINE | ERR `ZONE IS OFFLINE` | — |

### FINISH ZONE（表 16，4.4.3.2.4）

| 起始态 | 结果 | 终止态 |
|---|---|---|
| EMPTY / CLOSED | OK（先隐式打开，需资源；不足则 ERR） | FULL |
| IMPLICIT_OPEN / EXPLICIT_OPEN | OK | FULL |
| FULL | NOOP | FULL |
| READ_ONLY | ERR `ZONE IS READ ONLY` | — |
| OFFLINE | ERR `ZONE IS OFFLINE` | — |

封口把没写满的区域提前标记为 FULL，写指针推进到 zone capacity，WPValid=false。

### RESET WRITE POINTER（表 27，4.4.3.2.5）

| 起始态 | 结果 | 终止态 |
|---|---|---|
| EMPTY | NOOP | EMPTY |
| IMPLICIT_OPEN / EXPLICIT_OPEN / CLOSED / FULL | OK，数据作废 | EMPTY |
| READ_ONLY | ERR `ZONE IS READ ONLY` | — |
| OFFLINE | ERR `ZONE IS OFFLINE` | — |

RESET 是 FULL 唯一的正常出口。

## 3. 写入规则（4.4.3.4.1）

顺序写必需区域只在 IMPLICIT_OPEN / EXPLICIT_OPEN 下可写。对 EMPTY/CLOSED
写会先做资源管理并隐式打开。一次写必须同时满足，否则**一字节都不写**并报错：

| 违规 | 内部错误 | ZBC sense |
|---|---|---|
| 长度不是物理块（最小写入单位）整数倍 | `ErrUnalignedWrite` | UNALIGNED WRITE COMMAND |
| 起始 LBA ≠ 写指针 | `ErrInvalidWritePointer` | UNALIGNED WRITE COMMAND |
| 结束 LBA 越过区域边界 | `ErrWriteBoundary` | WRITE BOUNDARY VIOLATION |
| 超过 zone capacity | `ErrBeyondCapacity` | 容量外 LBA 不可访问 |
| 对 FULL 写 | `ErrFull` | ILLEGAL REQUEST |
| 对 READ_ONLY 写 | `ErrReadOnly` | ZONE IS READ ONLY |
| 对 OFFLINE 写 | `ErrOffline` | ZONE IS OFFLINE |
| 打开/激活资源不足 | `ErrInsufficientResources` | INSUFFICIENT ZONE RESOURCES |

写指针到达 zone capacity（不是 zone size）即转 FULL。

## 4. 读取规则（4.4.3.4.2 / 4.4.3.4.3）

- 结束 LBA 小于写指针：正常返回数据。
- 读到写指针之后未写过的位置：
  - `URSWRZ=0`：`ErrReadInvalidData`（ATTEMPT TO READ INVALID DATA）；
  - `URSWRZ=1`：返回最后一次初始化模式（本模拟器为全零），不改变状态。
- OFFLINE 任何读都报 `ErrOffline`；READ_ONLY 仍可读；FULL 全区可读。
- 容量之外的 LBA 读报 `ErrBeyondCapacity`。

## 5. 资源管理（4.4.3.2.6 manage open zone resources）

进入打开态前：

1. 若 active（IMP/EXP_OPEN + CLOSED）数已达 `MaxActive`，且目标不是已激活
   的 CLOSED 区，则失败 `INSUFFICIENT ZONE RESOURCES`；
2. 若 open 数小于 `MaxOpen`，成功；
3. 否则设备可关闭一个 IMPLICIT_OPEN 的 LRU 区域腾位（显式打开区不可被
   设备关闭），找不到则失败。

审计层把设备实际选中的 LRU 受害者传给参照模型，两边用同一受害者做同构
迁移，保证自动关闭也被逐命令核对。

## 6. 参照模型如何独立于磁盘

- `internal/reference/model.go` 不持有任何数据，只维护 `{state, wp}`，
  用上面的表和规则独立推导每条命令的预期；
- `internal/disk/disk.go` 是真实行为实现，内部还有数据块、计数、并发锁；
- 两者数据结构、判定代码分别编写。`Audited` 在每条命令前后比对
  成功/失败、错误类别、状态、WP、WPValid 五项；
- `Reconcile()` 不定期、独立地用参照全量快照再对一遍盘报告。

自测要求所有这些比对全程为 0 分歧，才判定“盘从未接受不合规写入”。

## 7. 与标准的刻意简化（模拟器范围）

- 用字节地址模拟 LBA，最小写入单位即物理块；
- 未实现 SCSI 命令字节编码，只实现其语义与错误类别；
- READ/WRITE 不跨区域（标准要求命令在设备内拆分，存储层负责拆分）；
- 普通区域的随机写仍按最小写入单位对齐提交；
- 初始化模式固定为全零。
