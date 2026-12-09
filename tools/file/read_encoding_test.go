package file

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/transform"
)

// gbkBytes 用编码器生成 GBK 字节，避免手写十六进制常量出错。
func gbkBytes(t *testing.T, s string) []byte {
	t.Helper()
	out, _, err := transform.Bytes(simplifiedchinese.GBK.NewEncoder(), []byte(s))
	if err != nil {
		t.Fatalf("生成 GBK 字节失败: %v", err)
	}
	return out
}

func gb18030Bytes(t *testing.T, s string) []byte {
	t.Helper()
	out, _, err := transform.Bytes(simplifiedchinese.GB18030.NewEncoder(), []byte(s))
	if err != nil {
		t.Fatalf("生成 GB18030 字节失败: %v", err)
	}
	return out
}

// TestDecodeContentGBK 验证 GBK 字节能被正确还原成中文。
//
// 回归点：decodeSimplifiedChinese 之前是一个「简化实现」，其核心
// gbkToRune 无论输入什么都返回 U+FFFD，于是任何 GBK 文件读出来都是
// "����" —— 从调用方视角看就是「encoding=gbk 参数不生效」。
func TestDecodeContentGBK(t *testing.T) {
	const want = "中文测试 ABC"
	got := decodeContent(gbkBytes(t, want), "gbk")
	if got != want {
		t.Errorf("GBK 解码结果错误\n got=%q\nwant=%q", got, want)
	}
}

// TestDecodeContentGBKAliases 常见的中文编码别名都应指向同一套码表，
// 否则调用方写 cp936 / gb18030 就会静默拿到乱码。
func TestDecodeContentGBKAliases(t *testing.T) {
	const want = "中文"
	raw := gbkBytes(t, want)
	for _, enc := range []string{"gbk", "gb2312", "gb18030", "cp936", "x-gbk"} {
		if got := decodeContent(raw, enc); got != want {
			t.Errorf("encoding=%s 解码结果错误: got=%q want=%q", enc, got, want)
		}
	}
}

// TestDecodeContentGB18030FourByte 验证 GB18030 独有的四字节字符
// （超出 GBK 双字节范围）不会被当成乱码。
func TestDecodeContentGB18030FourByte(t *testing.T) {
	const want = "表情😀结尾"
	raw := gb18030Bytes(t, want)
	if got := decodeContent(raw, "gb18030"); got != want {
		t.Errorf("GB18030 四字节字符解码失败\n got=%q\nwant=%q", got, want)
	}
	// 同一段字节按 GBK 解码必然失败，此时应保留字节而不是整段丢失
	if got := decodeContent(raw, "gbk"); got == "" {
		t.Error("GBK 无法解码时不应返回空串（应退回 latin-1 保留字节）")
	}
}

// TestFileReadToolGBKFile 端到端：GBK 编码的文件经 FileReadTool 读出的
// Content 必须是正确的中文，且 Encoding 字段如实反映 gbk。
func TestFileReadToolGBKFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gbk.txt")
	body := "第一行中文\n第二行中文\n"
	if err := os.WriteFile(path, gbkBytes(t, body), 0o644); err != nil {
		t.Fatal(err)
	}

	out, err := FileReadTool(FileReadInput{FilePath: path})
	if err != nil {
		t.Fatalf("FileReadTool 返回 error: %v", err)
	}
	if !out.Exists {
		t.Fatalf("文件应存在: %s", out.Message)
	}
	if out.Encoding != "gbk" {
		t.Errorf("自动编码检测应识别为 gbk，实际 %q", out.Encoding)
	}
	got := strings.TrimRight(out.Content, "\n")
	want := strings.TrimRight(body, "\n")
	if got != want {
		t.Errorf("读取内容错误\n got=%q\nwant=%q", got, want)
	}
}

// TestFileReadToolExplicitGBK 显式指定 encoding=gbk 时同样要正确。
func TestFileReadToolExplicitGBK(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "explicit.txt")
	if err := os.WriteFile(path, gbkBytes(t, "显式指定编码"), 0o644); err != nil {
		t.Fatal(err)
	}

	out, err := FileReadTool(FileReadInput{FilePath: path, Encoding: "gbk"})
	if err != nil {
		t.Fatalf("FileReadTool 返回 error: %v", err)
	}
	if strings.TrimSpace(out.Content) != "显式指定编码" {
		t.Errorf("显式 GBK 解码失败: got=%q", out.Content)
	}
}
