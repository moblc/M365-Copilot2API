# Agent 和三端点兼容性

## 请求与工具结果

`/v1/chat/completions`、`/v1/responses`、`/v1/messages` 共用请求执行核心和结构化流事件；各自的适配层负责输出原生客户端协议。Responses 适配了 function/custom tool 调用及结果、namespace、additional_tools、调用 ID、输出项生命周期和递增 sequence_number。

网关不会在服务器上替客户端执行 shell 或编辑本地文件。工具执行由 Codex、OpenCode、Claude Code 等客户端完成，执行结果必须通过对应的 tool 消息回传。空结果也表示调用已返回，但不等于执行成功。执行状态以显式错误标记、退出码等可靠信息为准。文件变更未经核实，不应宣称已独立验证。

M365 ChatHub 的网页模式不等同于原生 OpenAI / Anthropic 工具 API。网关使用提示和严格的工具调用信封转换协议：

- 普通 JSON、代码块和工具示例按文本处理。只有显式工具信封、独立的兼容旧式工具块或上游原生工具事件才可能进入调用解析；工具名称、参数、选择约束均检查。
- 工具开启时需要缓冲单轮上游回答，避免把尚未判断的工具协议碎片流给客户端。普通无工具对话仍然增量输出。
- 不重复执行已核实的相同修改；连续无进展达到预算后停止派发工具并要求模型总结已有证据。真实失败仍允许合理修复。
- 不支持把 Responses 的 item_reference 自动解析成未知远端对象；请发送实际输入或可用的 previous_response_id。不会模拟真正的上游 tool_search 或原生推理 token 预算。

## 隔离和模型能力

对带工具或工具历史的请求，默认采用完整历史、独立上游对话。只有明确会话标识（如 X-M365-Session-Id 或 session_key）才复用绑定；prompt_cache_key 单独不构成会话授权。此类独立对话也关闭跨对话记忆。不要让多个并发任务共用同一个显式会话 ID。

Responses 的 previous_response_id 按 API Key、user、显式会话隔离；只接受匹配的完整工具结果，失败会释放续轮占用以允许重试。成功的父响应仅能续接一次，内存中的响应节点最长保留一小时，进程重启后需要重新提交完整历史。升级后旧的按 user 存储的 session_key 绑定可能需要重新建立。上游已输出文本、推理事件或工具调用时，不再换账号把另一段输出拼进当前流。

模型的公开名字和显示名称是网关映射。上游实际选择的是 ChatHub tone（例如 Chat、Magic、Reasoning），而不是独立的 GPT 原生推理预算。固定 tone 的模型映射不会因为客户端传入另一 reasoning_effort 而改用别的 tone。可以从 HTTP 响应头 X-M365-Effective-Tone 和 X-M365-Reasoning-Mode 检查本轮选择。

## 调试 Codex / New API / OpenCode

1. 管理控制台「设置」里将日志级别设为 debug 并保存。若没有已保存的设置，也可通过环境变量 M365_LOG_LEVEL=debug 配置初始默认值。
2. 正常复现一次问题后，Docker 部署在项目根目录执行：

   ```sh
   tail -F ./data/debug-logs.jsonl
   ```

   日志按请求完成后写入；首次请求完成前文件可能尚不存在。requestId 关联客户端请求、上游调用、脱敏账号/对话标识、工具状态和耗时。默认只采集元数据。
3. 仅在确实需要比对消息内容时，将项目 .env 中 M365_DEBUG_CAPTURE_CONTENT 设置为 1，重新创建容器：

   ```sh
   docker compose up -d --build
   ```

   保持日志级别为 debug。此时可采集客户端 JSON、网关 SSE/JSON 和标准化的 ChatHub 响应内容（不是原始 WebSocket 帧），每类内容有 256 KiB 上限；截断内容会标记。日志约 5 MiB 轮转，保留两个历史文件。

   结构化凭据字段会脱敏，但自由文本、源码、工具参数、终端输出仍可能含有秘密。不要把原始日志公开或直接上传；排查完关闭内容采集和 debug，并妥善处理已生成的日志。

## 本地测试

```sh
go test ./... -count=1
go test ./internal/web -run '^TestAgent' -count=1
```

回放测试使用脱敏的合成样例，不发送真实上游请求、不执行客户端命令、不创建用户文件。真实 M365 账号、客户端版本和网络链路仍需部署后验证。
