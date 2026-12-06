# 平台端（UAS）：SIP 服务器一侧

`platform/sip` 是一个 GB/T 28181 平台：设备向**你**注册。基于
[gosip] 构建，处理 REGISTER/保活/目录/INVITE 全生命周期；持久化
由你注入，事件由你消费。


## 平台交互时序

从平台一侧看，设备生命周期的典型消息流（方向与注册/保活周期参数由设备侧决定，平台应答）：

```mermaid
sequenceDiagram
    participant D as 设备（UAC）
    participant P as platform/sip
    D->>P: REGISTER（摘要认证）
    P-->>D: 401（challenge）/ 200 OK
    loop 保活周期
        D->>P: MESSAGE Keepalive
        P-->>D: 200 OK
    end
    P->>D: MESSAGE Catalog / DeviceInfo 查询
    D-->>P: MESSAGE 响应（经持久化补全）
    P->>D: INVITE（点播 / 回放）
    D-->>P: 200 OK（SDP answer）
    P->>D: BYE
    D-->>P: 200 OK
```

## 安装

```bash
go get github.com/mickeyzzc/gb28181-go@v0.16.2
```

## Config

```go
cfg := sip.Config{
    Enabled:               true,
    SIPListen:             ":5060",
    ServerID:              "34020000002000000001",
    Realm:                 "3402000000",
    Password:              "secret",
    UserAgent:             "",                  // "" = "gb28181-go"
    InviteResponseTimeout: "32s",               // Go 时长字符串
    PortRange:             "30000-30050",       // RTP 媒体端口池
    AllowedDeviceIDs:      nil,                 // nil = 允许任意设备
}
```

`UserAgent` 是中性化覆盖点——默认值不带产品品牌；上游指纹检查
UA 时才需要设。`InviteResponseTimeout` 界定 `InviteChannel` 等设备
INVITE 应答的上限。

## 持久化：DeviceStore

数据库归你；服务器调用：

```go
type DeviceStore interface {
    UpsertGB28181Device(ctx, GB28181Device) error
    UpsertGB28181Channel(ctx, GB28181Channel) error
    ListGB28181Devices(ctx) ([]GB28181Device, error)
    ListGB28181Channels(ctx, deviceID string) ([]GB28181Channel, error)
    MarkDeviceOffline(ctx, id) error
    BindChannelCamera(ctx, channelID, cameraID) error
    GetGB28181Device(ctx, id) (*GB28181Device, error)
    DeleteGB28181Device(ctx, id) error
    DeleteGB28181Channel(ctx, channelID) error
}
```

测试与 `gb28181 platform-uas` 子命令（`cmd/gb28181/` 里的可运行集成样例）自带内存实现。

## 事件：EventBus

```go
bus := sip.NewEventBus(64) // 有损:慢消费者丢事件,绝不阻塞
// 订阅设备上/下线、告警、注册事件
```

总线刻意有损——事件是通知，不是队列。

## 会话与活性

- 注册经 digest 挑战（`qop=auth`）；保活 MESSAGE 驱动活性——静默
  超时即经 `MarkDeviceOffline` 标记离线。
- INVITE/BYE 会话走 `SessionManager`，`platform.FrameHub` 扇出给
  多个观看者。
- 接收路径：RTP 重组（UDP 与 TCP 被动）、抖动缓冲、SSRC 锁定、
  MPEG-PS 解复用回 NAL。

## 目录变更与通道退役

目录是设备的权威通道清单。当一条 MESSAGE 携带**完整**清单时，设备不再
上报的通道会被退役（#177）：停掉其媒体会话、删除持久化行，并通过可选的
`CameraRetirer` 接口（`RetireGB28181Camera(deviceID, channelID)`）请宿主
归档绑定的相机。该接口从已注入的 `CameraEnroller` 值上断言获得——现有
enroller 实现无需修改即可编译。

退役会销毁宿主侧数据，因此只在能证明清单完整时才执行：

- `SumNum` 必须存在且与条目数一致——分页目录（一页一条 MESSAGE，
  `SumNum` 为总数）仍按累加合并，不带 `SumNum` 的消息永不触发退役；
- 清单里必须至少有一个真实（非 `Parental`）通道——空目录或纯组织树
  异常不会清空设备；
- 设备自身伪通道有独立生命周期（#352/#105），不走这条退役路径。

宿主重启后，数据库里来自上次运行的通道行不在内存注册表中；第一条完整
目录同样会比对并清掉这些过期行，通道在宿主停机期间被删除也不会留下死条目。

自动注册与退役可能并发：`EnsureGB28181Camera` 在后台 goroutine 中运行，
宿主可能还没来得及绑定相机，完整目录就已把通道退役。库按
`(deviceID, channelID)` 记录在途注册；退役落在注册途中时，会在 `Ensure`
返回后再次调用 `RetireGB28181Camera` / `ArchiveGB28181Camera`，确保迟到的
相机被归档（#180）。宿主因此必须把这两个回调当作**幂等**操作——`Ensure`
可能与其并发执行。

## PTZ 控制

`platform.NewPTZController(devices, sender)` 构造 § A.3/A.4 的 PTZ、预置位、
巡航、FI 镜头与辅助开关指令发送器。**目录里的 `PTZType` 默认只当参考值**：
真实云台机也会把它报成 0（海康 DS-2CD2225Y，#174），因此控制器默认照发
指令、由设备应答——国标 PTZ 指令本身幂等，固定枪机收到也无副作用。

```go
ctrl := platform.NewPTZController(devices, sipServer) // 默认：不按目录值拦截

// 严格模式（可选）：恢复按目录能力拦截——PTZType 0 全部拒绝
// （ErrPTZUnsupported），仅云台（1）拒绝变倍（ErrZoomUnsupported）。
strict := platform.NewPTZController(devices, sipServer, platform.WithPTZTypeGate())

// 通道级覆盖：严格模式下给个别误报通道开/关能力，按通道 ID 生效，
// 目录刷新（重建 Channel）后仍保留。
_ = strict.SetChannelPTZTypeOverride("34020000001320000001", 2)
strict.ClearChannelPTZTypeOverride("34020000001320000001")
```

## 真机怪癖补丁

服务器带着从真实设备学来的补丁：投机 ACK、对话框重置、REGISTER
源端口轮换、长 GOP IDR 看门狗。它们按检测到的行为激活，不靠配置。

## 一致性

`conformance/` 在本机把真实 `device.Server` 对上真实平台 SIP 服务
器——REGISTER+digest → 目录 → 保活 → INVITE 点播 → 逐字节 RTP/PS
往返 → BYE——每次 CI 都跑，含 SIPS（TLS）变体。改了任一侧，这套
件是裁判。

[gosip]: https://github.com/ghettovoice/gosip
