package users

type Locale struct {
	Tag  string
	Name string
}

// Sorted by Name: the settings dropdown shows them in this order.
var Locales = []Locale{
	{"ar-SA", "Arabic (Saudi Arabia)"},
	{"zh-CN", "Chinese (China)"},
	{"zh-HK", "Chinese (Hong Kong)"},
	{"zh-TW", "Chinese (Taiwan)"},
	{"cs-CZ", "Czech (Czechia)"},
	{"da-DK", "Danish (Denmark)"},
	{"nl-NL", "Dutch (Netherlands)"},
	{"en-AU", "English (Australia)"},
	{"en-CA", "English (Canada)"},
	{"en-IN", "English (India)"},
	{"en-GB", "English (United Kingdom)"},
	{"en-US", "English (United States)"},
	{"fil-PH", "Filipino (Philippines)"},
	{"fi-FI", "Finnish (Finland)"},
	{"fr-CA", "French (Canada)"},
	{"fr-FR", "French (France)"},
	{"de-DE", "German (Germany)"},
	{"el-GR", "Greek (Greece)"},
	{"he-IL", "Hebrew (Israel)"},
	{"hi-IN", "Hindi (India)"},
	{"hu-HU", "Hungarian (Hungary)"},
	{"id-ID", "Indonesian (Indonesia)"},
	{"it-IT", "Italian (Italy)"},
	{"ja-JP", "Japanese (Japan)"},
	{"ko-KR", "Korean (South Korea)"},
	{"ms-MY", "Malay (Malaysia)"},
	{"nb-NO", "Norwegian Bokmål (Norway)"},
	{"pl-PL", "Polish (Poland)"},
	{"pt-BR", "Portuguese (Brazil)"},
	{"pt-PT", "Portuguese (Portugal)"},
	{"ro-RO", "Romanian (Romania)"},
	{"ru-RU", "Russian (Russia)"},
	{"es-MX", "Spanish (Mexico)"},
	{"es-ES", "Spanish (Spain)"},
	{"es-US", "Spanish (United States)"},
	{"sv-SE", "Swedish (Sweden)"},
	{"th-TH", "Thai (Thailand)"},
	{"tr-TR", "Turkish (Türkiye)"},
	{"uk-UA", "Ukrainian (Ukraine)"},
	{"vi-VN", "Vietnamese (Vietnam)"},
}

func IsLocale(tag string) bool {
	for _, l := range Locales {
		if l.Tag == tag {
			return true
		}
	}
	return false
}
