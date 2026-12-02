# DriveBridge 已确认问题清单（0.2.32，2026-11-25~30 实测）

> 环境：Windows 11 x64，DriveBridge v0.2.32（官方未签名预览包，GitHub Release `drivebridge-v0.2.32`），飞书企业版共享文件夹场景（约 1908 个目录条目、11 个共享文件夹）。代码验证基于仓库 commit `0009ff3dc`（0.2.32 发布版本）。
> 以下问题均经过代码级验证 + 实机复现，非猜测。

---

## 问题 1（P0）：旧 createop 阻塞同 entry 的所有新任务 —— 死锁核心

### 结论：**真实存在**

### 代码位置
`internal/bridge/sync/create.go:50-52`

```go
for i := range creates {
    if creates[i].JobID == j.ID {
        op = &creates[i]
        break
    }
}
if op != nil && op.NeedsAttention {
    return en, store.ErrCreateNeedsAttention
}
```

### 触发方式（完整复现链）
1. 上传一个 md 文件到挂载目录（DriveBridge 会以 `DriveBridge-pending-<id>` 临时名创建云端文档）
2. **在创建请求的确认回执返回前**（网络抖动 / 进程重启 / token 过期等任何导致结果未确认的原因）中断
3. 该文件的 createop 进入 `unknown` 态并最终 `NeedsAttention=true`
4. 之后**任何操作都无法解除**：
   - `upload recover --action recheck` → 若云端文件已删除，`location_changed`/`not_found` 循环（`create.go:210`）
   - `upload recover --action recreate --confirm-recreate` → 被 `create_recovery.go:117` 拒绝（bound 态 Token 非空 / CandidateToken 残留时）
   - 本地修改文件重新保存 → 被 `create.go:50-52` 拦截（新 job 排队但永不派发，因为旧 op `NeedsAttention`）
   - 本地删除后重建同名 → 同样被拦
5. 实测：该状态持续 4 天，核验 attempts 从 208 累计到 909（每 5 分钟一轮全部超时/失败），文件永远无法同步

### 影响
- 单个文件的死锁会**永久卡死该 entry**，除非人工编辑内部数据库（boltDB `createops` bucket）
- 本次通过将 3 条 createop 的 `state: bound → finished`（产品校验认可的合法孤儿态）临时解锁，但同类场景（`unknown` 态）无等价合法出口

### 建议修复方向
- `recheck` 得到"云端文件不存在"类结论时，应允许 createop 转入可 recreate 的状态（当前 Token/CandidateToken 残留会永久阻塞）
- 或提供管理命令：显式作废指定 entry 的 createop（保留 blob 与审计记录）

---

## 问题 2（P1）：namespace 队列的相关性阻塞 —— 前序失败卡住后续相关动作

### 结论：**真实存在**（机制实锤，实际影响待观察）

### 代码位置
`internal/bridge/sync/namespace.go:46-52`

```go
blocked := false
for j := 0; j < i; j++ {
    if !completed[list[j].Op.ID] && relatedNamespaceWork(list[j], work) {
        blocked = true
        break
    }
}
if blocked {
    continue
}
```

### 触发方式
1. 一个 namespace 动作（move/rename/delete）派发后结果未确认（`dispatched_unconfirmed`）
2. 该动作未进入 `completed` 集合
3. 队列中所有与之**相关**的后续动作（同一 entry / 同一目录树分支）每轮都被 `blocked → continue` 跳过
4. 实测：3 条 `namespace_result_unconfirmed` issue 挂 24 小时以上不收敛，关联 entry 的 rename 停滞

### 说明
- 循环本身失败后是 `continue`（不是 break），cursor 会推进——**单个动作失败不阻塞无关动作**（此前的"break 阻断整轮"判断不准确，予以修正）
- 但**相关性阻塞**是实打实的：前序动作不完结，同分支的后续动作永远跳过
- 由于动作结果是 `dispatched_unconfirmed`（不确定成功还是失败），产品不敢跳过它——设计上安全，但缺少"人工确认结果"的出口

### 建议修复方向
- `inspect_diagnostic` 应提供人工介入入口（如"我已确认云端实际状态，标记完结"）
- 或对 dispatched_unconfirmed 超过 N 小时的动作提供查询云端实际状态并强制完结的命令

---

## 问题 3（P1）：目录刷新对特定目录持续失败，导致 stale 不收敛 + 登录过期无提醒（复合问题）

### 结论：**真实存在**（复合：部分为产品缺陷，部分需产品日志定位）

### 现象
- 1908 个目录条目重置重建后，`stale` 消化在 ~1900 停滞（30 分钟窗口净下降≈0，波动 ±3）
- 持续失败的目录：
  - `共享目录/newapi增加折扣功能`（顶层）
  - `共享目录/鑫诺维PCCW专用渠道测试`（顶层）
  - `共享目录/MiniMax-H3信息整理/测试结果` 下几十个深层训练数据目录（`source_data/parallel_*` 等）
- 失败条目进入 `failed` + `next_attempt` 重试循环，反复回填 stale，抵消其他目录的消化

### 附带缺陷（问题 3a）：登录过期无提醒
- user token 过期后（约 2 小时有效期），产品**静默退化到 bot 身份**，所有文档 API 请求本地被拒（`ErrNotDispatched`，无网络调用）
- 无任何"登录过期请重新授权"提醒；错误被分类为 `unsupported_content` 等误导性代码
- 实测影响：4 天里核验空转 700+ 轮（attempts 208→909），用户完全无感知
- 重新扫码授权后目录刷新恢复（官方诊断确认 `auth_required`/`wait_auth` 曾是刷新失败原因之一，`api_code=1061004`）

### 已排除的原因（实测）
- ~~登录态~~（重新登录后 stale 依旧不收敛）
- ~~内容格式~~（挂载目录全部 md 用产品同款 Encode/NormalizeForMerge 实测通过）
- ~~调度睡死~~（重启后刷新循环活跃，`last_refreshed` 持续更新，`refreshing=1`）
- ~~限速~~（30 分钟零净消化，非速率问题）

### 需产品日志定位的点
- 对失败目录的 `drive files list --folder-token <token>` 到底返回什么（本地无法用有效身份手动复现）
- 是飞书 API 侧错误（目录深度/条目数/权限）还是 CLI 传输层问题

### 建议修复方向
- failed 目录的诊断信息中记录具体 API 错误码（当前 `错误原因尚未识别`）
- failed 超过 N 次后提供"跳过该目录继续收敛"的选项（避免整树卡住）

---

## 已验证正常的部分（供对照）

| 项 | 状态 |
|---|---|
| 登录/授权流程 | ✅ 扫码登录成功，token 写入 registry |
| 挂载/WinFsp | ✅ 挂载稳定，文件视图正常 |
| 内容编码器 | ✅ 全部挂载目录 md（含新版）Encode/NormalizeForMerge 通过（0.2.32 源码编译实测）|
| 目录刷新机制本身 | ✅ 循环活跃，`last_refreshed` 持续更新，`refreshing=1` |
| cp 覆盖 vs 直接写入 | ⚠️ 行为差异（非 bug 但易踩坑）：复制覆盖同名文件不触发同步检测，必须"直接写入"（编辑器保存/程序写）才 staged |
| State 重置 | ✅ 有效（备份后删 `State\mounts\<id>` + 重启 = 以云端为基准全量重建）|

---

## 数据状态

- 全程数据无损：涉及文档云端+本地内容一致（SHA-256 已验证）
- 备份：`State\mounts_backup_20261125\`（137MB 完整旧状态库）+ `store.db.bak_pre_cleanup_20261125`
- 本地挂载目录遗留 3 个 `DriveBridge-pending-*` 云端临时文档（rename 队列停滞所致，飞书网页可见，可手动改名或删除）
