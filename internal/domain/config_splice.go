package domain

import (
	"strings"

	"gopkg.in/yaml.v3"
)

// ReplaceConfigKey 把 YAML 原文里顶层键 key 的那一段换成 block(完整的若干行,以换行结尾),没有就追加在末尾;
// 其余文本逐字节保留。整份解析再序列化会丢注释、打乱顺序,所以按行替换。
// block 为空表示删掉这一段。段内原有的注释随段一起替换掉。
func ReplaceConfigKey(raw, key, block string) (string, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
		return "", Fail(ErrInvalidArgument, CodeConfigValueInvalid, "配置不是合法的 YAML").WithDesc("解析失败: %v", err)
	}
	lines := strings.SplitAfter(raw, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	start, end := len(lines), len(lines)
	if len(doc.Content) > 0 {
		root := doc.Content[0]
		if root.Kind != yaml.MappingNode || root.Style&yaml.FlowStyle != 0 {
			return "", Fail(ErrInvalidArgument, CodeConfigValueInvalid, "配置顶层必须是逐行书写的映射，请在配置中心里改")
		}
		for i := 0; i < len(root.Content); i += 2 {
			if root.Content[i].Value != key {
				continue
			}
			start = root.Content[i].Line - 1
			if i+2 < len(root.Content) {
				end = root.Content[i+2].Line - 1
				// 下一个键上方顶格的注释和空行属于它，不属于被替换的这一段。
				for end > start+1 && (strings.TrimSpace(lines[end-1]) == "" || strings.HasPrefix(lines[end-1], "#")) {
					end--
				}
			} else {
				// 末尾的文档结束符、顶格注释和空行保留。
				for end > start+1 && (strings.TrimSpace(lines[end-1]) == "" || strings.HasPrefix(lines[end-1], "#") || strings.HasPrefix(lines[end-1], "...")) {
					end--
				}
			}
			break
		}
	}
	head, tail := strings.Join(lines[:start], ""), strings.Join(lines[end:], "")
	if block != "" && head != "" && !strings.HasSuffix(head, "\n") {
		head += "\n"
	}
	out := head + block + tail
	if _, err := ParseConfigYAML(out); err != nil {
		return "", err
	}
	return out, nil
}
