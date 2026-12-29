// Package netdiskname -- 网盘文件名校验规则（design §10）。
//
// 关键点：校验的是**网盘的规则**，不是本地文件系统的规则。
// Linux 本地允许的字符比 Windows 多，但目标是百度网盘，两边必须共用同一份规则表，
// 否则 Linux 扫到的文件会传到一半失败（design §10 跨平台一致性要求）。
//
// 拦截时机：扫描阶段（记 CONFLICT 状态），绝不等到上传时才发现（"传到一半失败，
// 前面几千文件白传"是 design §10 列举的头号坑）。
package netdiskname

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// 非法字符（Windows 风格 + 反斜杠兜底；`/` 是路径分隔符，逐组件校验时不会出现）
const illegalChars = `:*?"<>|\`

// maxComponentRunes -- 单组件最大长度（按 rune 计）。
// 网盘/Windows 的实限量级在 UTF-16 码元附近，这里取 255 rune 作为保守上限：
// 目标是"扫描阶段就能拦下明显超长的名字"，不是精确复刻某个文件系统的字节数规则。
const maxComponentRunes = 255

// 保留设备名（Windows 保留名，网盘同样不接受）。
// 含 COM^1^2^3 等上标数字变体（design §10：COM^1^2^3 上标变体）。
var reservedBase = map[string]bool{
	"con": true, "prn": true, "aux": true, "nul": true,
	"com1": true, "com2": true, "com3": true, "com4": true, "com5": true,
	"com6": true, "com7": true, "com8": true, "com9": true,
	"lpt1": true, "lpt2": true, "lpt3": true, "lpt4": true, "lpt5": true,
	"lpt6": true, "lpt7": true, "lpt8": true, "lpt9": true,
}

// 上标数字 → 归一化（COM123 等变体，design §10）
//
// 必须用码点写法而非字面量：这些字符是本表要**识别并消除**的目标，
// 不是输出字符。写成 '1' 字面量，在任何一次编码转换/批量替换中
// 都可能被顺手改掉，表就废了 —— 且编译能过、行为静默错误，最难查。
var superscriptDigits = map[rune]rune{
	0x00B9: '1', 0x00B2: '2', 0x00B3: '3', 0x2074: '4', 0x2075: '5',
	0x2076: '6', 0x2077: '7', 0x2078: '8', 0x2079: '9', 0x2070: '0',
}

// Validate -- 校验相对路径的每个组件。返回 nil = 网盘可接受。
func Validate(relPath string) error {
	if relPath == "" || relPath == "." {
		return nil
	}
	for _, comp := range strings.Split(relPath, "/") {
		if err := Component(comp); err != nil {
			return err
		}
	}
	return nil
}

// Component -- 校验单个路径组件。
//
// TODO(已知取舍)：不做 Unicode NFC 归一化 ---- 归一化会改变已有文件的远端路径，
// 引发大规模重命名，风险高于收益；如确需处理组合字符，另行评估后再引入。
func Component(name string) error {
	if name == "" {
		return fmt.Errorf("空文件名组件")
	}
	if n := utf8.RuneCountInString(name); n > maxComponentRunes {
		return fmt.Errorf("文件名过长（%d 字符，上限 %d；组件 %q）", n, maxComponentRunes, name)
	}
	if i := strings.IndexAny(name, illegalChars); i >= 0 {
		return fmt.Errorf("含网盘非法字符 %q（组件 %q）", string(name[i]), name)
	}
	// 控制字符（0x00–0x1F 与 0x7F DEL）：本地看不出问题，往往是归档/其它系统
	// 带进来的不可见脏数据，不在这里拦下就会"传到一半才失败"。
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("含控制字符 U+%04X（组件 %q）", r, name)
		}
	}
	if strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") {
		return fmt.Errorf("结尾不能是点或空格（组件 %q）----外部归档解压常见", name)
	}
	if strings.HasPrefix(name, " ") {
		return fmt.Errorf("开头不能是空格（组件 %q）", name)
	}

	// 保留设备名：取第一个点之前的基名，归一化上标数字后比对
	base := name
	if i := strings.IndexByte(name, '.'); i > 0 {
		base = name[:i]
	}
	if reservedBase[normalizeReserved(base)] {
		return fmt.Errorf("网盘保留设备名 %q（组件 %q）", base, name)
	}
	return nil
}

func normalizeReserved(s string) string {
	var b strings.Builder
	for _, r := range s {
		if n, ok := superscriptDigits[r]; ok {
			r = n
		}
		b.WriteRune(r)
	}
	return strings.ToLower(b.String())
}

// ErrPrefix -- 扫描入库时写入 last_err 的前缀（ClaimBatch 用它过滤，见 store.go）。
const ErrPrefix = "非法文件名: "

// Marked -- 判断 last_err 是否为本包产生的拦截记录。
func Marked(lastErr string) bool {
	return strings.HasPrefix(lastErr, ErrPrefix)
}

// SanitizeRemoteComponent -- 把本地文件名中百度 API 无法处理的字符替换为安全等价物。
//
// 实测背景（2026-12）：含数学 Unicode 变体（U+1D65E 等）、emoji（U+1F34E）、
// 全角竖线（U+FF5C）的文件名，秒传/分片上传/合并全部返回 -7 "该分享已删除或已取消"，
// 不是限流也不是路径不存在 —— 是 API 层的编码处理缺陷。
//
// 原则：只映射、不删除（保留可辨识度）；确定性（同输入 → 同输出）；
// 已安全的字符原样保留（不误伤正常中文、日文、韩文）。
func SanitizeRemoteComponent(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	for _, r := range name {
		switch {
		case r >= 0x1D400 && r <= 0x1D7FF:
			// 数学字母数字符号 → ASCII 对应字母
			b.WriteRune(mathAlphaToASCII(r))
		case r >= 0xFF01 && r <= 0xFF5E:
			// 全角 ASCII 变体（！-～）→ 半角；若半角仍是网盘非法字符则替换成 _
			half := r - 0xFEE0
			if strings.ContainsRune(illegalChars, half) {
				b.WriteRune('_')
			} else {
				b.WriteRune(half)
			}
		case r >= 0x1F000 && r <= 0x1FAFF:
			// emoji / 象形文字补充区 → 下划线
			b.WriteRune('_')
		case r >= 0x2600 && r <= 0x27BF:
			// 杂项符号 + 装饰符号（☀✂等）→ 下划线
			b.WriteRune('_')
		case r == 0x200B || r == 0x200C || r == 0x200D || r == 0xFEFF:
			// 零宽字符 → 去掉
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// SanitizeRemotePath -- 对 `/` 分隔的相对路径逐组件规范化。
func SanitizeRemotePath(relPath string) string {
	if relPath == "" {
		return relPath
	}
	parts := strings.Split(relPath, "/")
	for i, p := range parts {
		parts[i] = SanitizeRemoteComponent(p)
	}
	return strings.Join(parts, "/")
}

// mathAlphaToASCII -- 数学字母数字符号（U+1D400–U+1D7FF）→ 基本拉丁字母/数字。
// 同一字母有粗体/斜体/花体等 10+ 变体，统一映射到 ASCII 原形。
func mathAlphaToASCII(r rune) rune {
	// 每 32 个码点为一组：A-Z(26) + a-z(26) + 数字 0-9(10) 偏移量不同
	// U+1D400 起：Bold A-Z, Bold a-z, Bold 0-9, Italic A-Z, ...
	// 简化：用区间减法把最常见的几组映射回 ASCII。
	switch {
	case r >= 0x1D400 && r <= 0x1D419: // Bold A-Z
		return 'A' + (r - 0x1D400)
	case r >= 0x1D41A && r <= 0x1D433: // Bold a-z
		return 'a' + (r - 0x1D41A)
	case r >= 0x1D434 && r <= 0x1D44D: // Italic A-Z
		return 'A' + (r - 0x1D434)
	case r >= 0x1D44E && r <= 0x1D467: // Italic a-z
		return 'a' + (r - 0x1D44E)
	case r >= 0x1D468 && r <= 0x1D481: // Bold Italic A-Z
		return 'A' + (r - 0x1D468)
	case r >= 0x1D482 && r <= 0x1D49B: // Bold Italic a-z
		return 'a' + (r - 0x1D482)
	case r >= 0x1D49C && r <= 0x1D4B5: // Script A-Z
		return 'A' + (r - 0x1D49C)
	case r >= 0x1D4B6 && r <= 0x1D4CF: // Script a-z
		return 'a' + (r - 0x1D4B6)
	case r >= 0x1D4D0 && r <= 0x1D4E9: // Bold Script A-Z
		return 'A' + (r - 0x1D4D0)
	case r >= 0x1D4EA && r <= 0x1D503: // Bold Script a-z
		return 'a' + (r - 0x1D4EA)
	case r >= 0x1D504 && r <= 0x1D51D: // Fraktur A-Z
		return 'A' + (r - 0x1D504)
	case r >= 0x1D51E && r <= 0x1D537: // Fraktur a-z
		return 'a' + (r - 0x1D51E)
	case r >= 0x1D538 && r <= 0x1D551: // Double-Struck A-Z
		return 'A' + (r - 0x1D538)
	case r >= 0x1D552 && r <= 0x1D56B: // Double-Struck a-z
		return 'a' + (r - 0x1D552)
	case r >= 0x1D56C && r <= 0x1D585: // Bold Fraktur A-Z
		return 'A' + (r - 0x1D56C)
	case r >= 0x1D586 && r <= 0x1D59F: // Bold Fraktur a-z
		return 'a' + (r - 0x1D586)
	case r >= 0x1D5A0 && r <= 0x1D5B9: // Sans-Serif A-Z
		return 'A' + (r - 0x1D5A0)
	case r >= 0x1D5BA && r <= 0x1D5D3: // Sans-Serif a-z
		return 'a' + (r - 0x1D5BA)
	case r >= 0x1D5D4 && r <= 0x1D5ED: // Sans-Serif Bold A-Z
		return 'A' + (r - 0x1D5D4)
	case r >= 0x1D5EE && r <= 0x1D607: // Sans-Serif Bold a-z
		return 'a' + (r - 0x1D5EE)
	case r >= 0x1D608 && r <= 0x1D621: // Sans-Serif Italic A-Z
		return 'A' + (r - 0x1D608)
	case r >= 0x1D622 && r <= 0x1D63B: // Sans-Serif Italic a-z
		return 'a' + (r - 0x1D622)
	case r >= 0x1D63C && r <= 0x1D655: // Sans-Serif Bold Italic A-Z
		return 'A' + (r - 0x1D63C)
	case r >= 0x1D656 && r <= 0x1D66F: // Sans-Serif Bold Italic a-z ← iPаd 就在这段
		return 'a' + (r - 0x1D656)
	case r >= 0x1D670 && r <= 0x1D689: // Monospace A-Z
		return 'A' + (r - 0x1D670)
	case r >= 0x1D68A && r <= 0x1D6A3: // Monospace a-z
		return 'a' + (r - 0x1D6A3)
	// 数字段
	case r >= 0x1D7CE && r <= 0x1D7D7: // Bold 0-9
		return '0' + (r - 0x1D7CE)
	case r >= 0x1D7D8 && r <= 0x1D7E1: // Double-Struck 0-9
		return '0' + (r - 0x1D7D8)
	case r >= 0x1D7E2 && r <= 0x1D7EB: // Sans-Serif 0-9
		return '0' + (r - 0x1D7E2)
	case r >= 0x1D7EC && r <= 0x1D7F5: // Sans-Serif Bold 0-9
		return '0' + (r - 0x1D7EC)
	case r >= 0x1D7F6 && r <= 0x1D7FF: // Monospace 0-9
		return '0' + (r - 0x1D7F6)
	}
	return '_' // 未覆盖的数学变体兜底
}
