package l10n

// 后端生成、会显示到界面（Log 面板、错误提示、原生对话框）的文案的
// 统一翻译入口。语言由 App.SetUILang 同步，默认中文。

var lang = "zh"

// SetLang 设置后端文案语言（"zh" / "en"），其他值忽略。
func SetLang(l string) {
	if l == "en" || l == "zh" {
		lang = l
	}
}

// Lang 返回当前语言。
func Lang() string { return lang }

// Tr 按当前语言挑中文或英文。
func Tr(zh, en string) string {
	if lang == "en" {
		return en
	}
	return zh
}
