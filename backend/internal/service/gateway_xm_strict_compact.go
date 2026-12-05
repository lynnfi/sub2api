package service

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// xm 分支：strict 粘性会话放行 Claude Code 的压缩请求（/compact 与自动压缩）。
//
// 对话历史不是本网关产生的时候，400 会提示用户 /compact。压缩请求本身带着完整的外来历史，
// 所以单独放行：识别 Claude Code 固定的总结指令，把历史清洗成纯文本结构后转发——
//   - 删掉 thinking / redacted_thinking（外来签名在我们的账号上校验不过）；
//   - tool_use / tool_result 改写成文本（不能只删一边：接口要求两者成对；也不能都删：摘要会丢掉
//     做过的操作和读过的内容），过长截断；
//   - 其他非文本块（服务端工具结果等）丢掉，图片 / 文档保留在 user 消息里；
//   - 相邻同角色消息合并，开头必须是 user。
// 路由照常（会话已绑定就走绑定账号，否则正常调度并建立绑定），压缩完成后的"摘要 + 新问题"
// 请求不含 assistant，命中这个绑定落到同一账号。伪装成压缩请求最多拿到一次回答，之后带外来
// 历史的请求照样被末尾校验拦下。

// xmStrictCompactionMarkers Claude Code 压缩指令里固定出现的句子（手动 /compact 与自动压缩相同）。
var xmStrictCompactionMarkers = []string{
	"Your task is to create a detailed summary of the conversation so far",
}

const (
	xmStrictCompactToolInputMax  = 2000
	xmStrictCompactToolResultMax = 4000
)

func xmStrictIsCompactionRequest(isClaudeCode bool, lastUserText string) bool {
	if !isClaudeCode || lastUserText == "" {
		return false
	}
	for _, m := range xmStrictCompactionMarkers {
		if strings.Contains(lastUserText, m) {
			return true
		}
	}
	return false
}

func xmStrictTruncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return xmTruncateUTF8String(s, n) + "…[truncated]"
}

func xmTruncateUTF8String(s string, n int) string {
	return string(xmTruncateUTF8([]byte(s), n))
}

func xmStrictTextBlock(text string) map[string]any {
	return map[string]any{"type": "text", "text": text}
}

// xmStrictToolResultText tool_result 的 content（字符串或块数组）转成文本。
func xmStrictToolResultText(content gjson.Result) string {
	if content.Type == gjson.String {
		return content.String()
	}
	var b strings.Builder
	content.ForEach(func(_, block gjson.Result) bool {
		switch block.Get("type").Str {
		case "text":
			b.WriteString(block.Get("text").String())
			b.WriteString("\n")
		case "image":
			b.WriteString("[image]\n")
		case "document":
			b.WriteString("[document]\n")
		}
		return b.Len() < xmStrictCompactToolResultMax
	})
	return b.String()
}

// xmStrictSanitizeBlocks 把一条消息的 content 清洗成块数组。
func xmStrictSanitizeBlocks(role string, content gjson.Result) []any {
	if content.Type == gjson.String {
		if strings.TrimSpace(content.String()) == "" {
			return nil
		}
		return []any{xmStrictTextBlock(content.String())}
	}
	var out []any
	content.ForEach(func(_, block gjson.Result) bool {
		switch typ := block.Get("type").Str; typ {
		case "text":
			if t := block.Get("text").String(); strings.TrimSpace(t) != "" {
				out = append(out, xmStrictTextBlock(t))
			}
		case "tool_use", "server_tool_use":
			out = append(out, xmStrictTextBlock(fmt.Sprintf("[tool_use %s] %s",
				block.Get("name").String(), xmStrictTruncate(block.Get("input").Raw, xmStrictCompactToolInputMax))))
		case "tool_result":
			label := "[tool_result]"
			if block.Get("is_error").Bool() {
				label = "[tool_result error]"
			}
			out = append(out, xmStrictTextBlock(label+" "+xmStrictTruncate(xmStrictToolResultText(block.Get("content")), xmStrictCompactToolResultMax)))
		case "image", "document":
			if role == "user" {
				var v any
				if json.Unmarshal([]byte(block.Raw), &v) == nil {
					if m, ok := v.(map[string]any); ok {
						delete(m, "cache_control")
					}
					out = append(out, v)
				}
			}
		}
		return true
	})
	return out
}

// xmStrictSanitizeCompactionBody 清洗压缩请求的 messages，返回新的请求体。
func xmStrictSanitizeCompactionBody(body []byte) ([]byte, error) {
	type message struct {
		role   string
		blocks []any
	}
	var msgs []message
	gjson.GetBytes(body, "messages").ForEach(func(_, msg gjson.Result) bool {
		role := msg.Get("role").Str
		if role != "user" && role != "assistant" {
			return true
		}
		blocks := xmStrictSanitizeBlocks(role, msg.Get("content"))
		if len(blocks) == 0 {
			return true
		}
		if n := len(msgs); n > 0 && msgs[n-1].role == role {
			msgs[n-1].blocks = append(msgs[n-1].blocks, blocks...)
			return true
		}
		msgs = append(msgs, message{role: role, blocks: blocks})
		return true
	})
	if len(msgs) == 0 {
		return nil, fmt.Errorf("compaction request has no usable messages")
	}
	if msgs[0].role != "user" {
		msgs = append([]message{{role: "user", blocks: []any{xmStrictTextBlock("[conversation continued]")}}}, msgs...)
	}
	out := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, map[string]any{"role": m.role, "content": m.blocks})
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	return sjson.SetRawBytes(body, "messages", raw)
}

// XMStrictSanitizeBody 对任意请求体执行历史清洗（供 handler 自动重试使用）。
func (s *GatewayService) XMStrictSanitizeBody(body []byte) ([]byte, error) {
	return xmStrictSanitizeCompactionBody(body)
}
