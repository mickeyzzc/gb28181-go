# SVAC / GB35114 互操作共建：我们需要什么、怎么帮

本库已在 PS-over-RTP 上实现 GB35114 A/B/C 的**软件形态**（B 级：逐 AU
SM2/SM3 签名；C 级：VKEK 封装 VEK + SM4-OFB 载荷加密，INVITE SDP 协商），
线格式见 [GB35114 手册](gb28181-go-gb35114.md)。SVAC（GB/T 25724）视音频
在 `psmux` 里作为**不透明访问单元**透传（视频 stream_type `0x80`、音频
`0x9B`）——能复用/解复用，但不做解码。

**本库不是 GB35114 合规认证产品。** 软件形态的签名/密钥承载是本库定义并
文档化的；商用 SVAC 相机会把这些字段放进 SVAC 码流。SVAC 原生 B/C 互操作
因此离不开真实样例和联调窗口——本页就是向社区要这些东西。

## 最需要的四类帮助

1. **样例码流/抓包**：SVAC ES、GB28181 `.ps` 文件或 pcap。同一场景最好同时
   有**未加密版**和**签名/加密版**，并附会话的 SDP。
2. **真机借用/联调窗口**：可把平台地址指向我们测试平台、可注入测试证书的
   **SVAC 2.0（GB/T 25724-2017）C 级相机**，或 H.264→SVAC 转码网关/板卡。
   请说明型号、固件、视频加密用 SM1 还是 SM4、证书能否注入。
3. **证书/密钥测试向量**：**仅合成**的 SM2 设备/平台证书、VKEK/VEK 样例，
   以及生成命令（如 GmSSL）。不要发生产密钥。
4. **代码/测试**：本仓库的协议层 PR——先失败测试、再实现、CI 全绿、中英
   文档齐全，PR 里不写版本号（发版是另一件事）。

## 发送前先脱敏

用新增的 `svac-probe` 子命令：它只输出**元数据**——RTP 流、编码识别
（含 SVAC stream_type）、时间戳连续性、SDP 安全标记——**不含地址、载荷
字节、证书、密钥或设备 ID**，可直接贴到公开 issue：

```sh
tcpdump -i eth0 -s 0 -w tmp/capture.pcap 'udp host <platform>'
gb28181 svac-probe -pcap tmp/capture.pcap
gb28181 svac-probe -pcap tmp/capture.pcap -json
```

只支持经典 pcap（`tcpdump -w`）；pcapng 会被明确拒绝。pcap 留在 `tmp/`——
本仓卫生门禁拒绝抓包文件入库。

分享前删除或替换：

- 真实 IP、主机名、Wi-Fi SSID 和可定位你网络的端口；
- GB 设备/通道 ID（用 `GB-DEVICE-1` / `GB-CHANNEL-1` 占位）；
- 口令、私钥、令牌、生产用证书；
- 样例视频中的人脸、车牌等个人信息；
- 厂商 NDA 内容和任何内部保密材料。

公开 issue 必须公开安全。保密材料走 GitHub 私密安全报告或 README 中列出的
维护者邮箱；公开 issue 只贴 probe 报告。样例数据须允许测试用途使用；否则
请留在本地，我们只看元数据。

用 **"SVAC / GB35114 sample, hardware or test vector offer"** issue 模板提交，
或直接在既有互操作 issue 下回复。贡献者会在 CHANGELOG/文档里致谢，不需要
为此发版。

## 我们借鉴过的项目（未复制其代码）

| 项目 | 价值 |
|---|---|
| [GmSSL](https://github.com/guanzhi/GmSSL)（Apache-2.0） | SM2/SM3/SM4、证书、SM2 数字信封；向量生成与互操作对照 |
| [NanGBD-Android](https://github.com/nanguantong/NanGBD-Android)（Apache-2.0） | GB35114 A 级设备侧流程与控制信令；其 B/C 仍是 TODO |
| [ZLMediaKit](https://github.com/ZLMediaKit/ZLMediaKit) | PS/RTP 中 SVAC 透传（解码为闭源） |
| [libsvac3d](https://github.com/OpenIPC/libsvac3d) | SVAC 3 草案解码器（基于 uavs3d）——只作码流语法参考，不是 B/C 实现 |
| SVAC 联盟参考代码/解码 SDK | 会员免费、有知识产权承诺——**不可**搬进公开仓 |

架构铁律不变：线格式先在库里以 golden 测试落地，再由产品升 pin。SVAC 原生
解析会增量加入，并明确标注为**实验性互操作**，绝不当作合规认证声明。
