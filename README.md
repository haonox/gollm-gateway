# gollm-gateway
A lightweight LLM gateway in Go for AI agents — unified provider abstraction, token-aware rate limiting, streaming (SSE) proxy with fallback, and Prometheus observability.

## 当前进度

首个开发切片支持通过虚拟 Key 调用 Ollama 的非流式文本对话。网关按租户和逻辑模型名查找路由，并将 Ollama 的响应转换为 OpenAI Chat Completions 风格的 JSON。每条路由目前配置一个 Ollama Provider。

## 本地运行

需要 Go 1.27.1 或更高版本，以及运行在本机的 Ollama。启动 Ollama 服务后，下载示例配置使用的模型。

```sh
ollama pull qwen3:0.6b
cp config.example.yaml config.yaml
export TENANT_A_VIRTUAL_KEY="vk-$(openssl rand -hex 16)"
make build
./bin/gateway -config config.yaml
```

生成虚拟 Key 的示例使用 `openssl`。也可以在环境变量中设置自己的 `vk-` 凭据。配置接受整个值形如 `${VARIABLE}` 的虚拟 Key 引用。网关默认监听 `127.0.0.1:8080`。使用其他 Ollama 模型时，修改 `config.yaml` 里的 `model_map` 值。

示例将逻辑模型 `local-chat` 映射到 `qwen3:0.6b`，并用 `think: false` 关闭思考模式，让短回复的 Token 预算用于生成正文。省略 `think` 时使用 Ollama 的模型默认值。

在另一个终端设置相同的 `TENANT_A_VIRTUAL_KEY`，再发起请求。

```sh
curl -fsS http://127.0.0.1:8080/healthz
curl -fsS http://127.0.0.1:8080/readyz
curl -fsS http://127.0.0.1:8080/v1/chat/completions \
  -H "Authorization: Bearer ${TENANT_A_VIRTUAL_KEY}" \
  -H 'Content-Type: application/json' \
  -d '{"model":"local-chat","messages":[{"role":"user","content":"用一句话解释什么是 API 网关。"}],"max_tokens":128}'
```

`/healthz` 和 `/readyz` 正常时返回空的 HTTP 200。`/readyz` 确认网关已加载配置并完成路由装配。对话回复位于 `choices[0].message.content`，Ollama 提供的完整 Token 计数位于 `usage`。对话支持 `system`、`user` 和 `assistant` 文本消息，以及可选的 `temperature`、`top_p` 和 `max_tokens`。`max_tokens` 缺省时限制为 2048。请求日志写到标准错误，可用响应头 `X-Request-ID` 查找对应记录。

## 本地检查

```sh
make test vet
go test -race ./...
```

测试使用 Go 的 `httptest` 模拟 Ollama，覆盖协议转换、鉴权与模型权限、请求校验、上游故障、超时和取消传播。
