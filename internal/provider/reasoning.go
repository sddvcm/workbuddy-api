package provider

import "encoding/json"

// CatalogReasoning WorkBuddy 系模型目录里的 reasoning 对象，只取思考档位声明。
//
// 实测形状（国内版 /console/enterprises/personal/models）：
//
//	{"supportedEfforts":["low","high","max"],"defaultEffort":"high","summary":"auto",...}
//
// 部分模型（如 auto）只有 {"effort":"high","summary":"auto"}，即没有可选档位。
type CatalogReasoning struct {
	SupportedEfforts []string
	DefaultEffort    string
}

// UnmarshalJSON 容错解析：档位只是展示用的附加信息，形状对不上时当作未声明，
// 不能让一个模型的异常字段连累整份目录解析失败。
func (r *CatalogReasoning) UnmarshalJSON(b []byte) error {
	*r = CatalogReasoning{}
	var raw struct {
		SupportedEfforts []string `json:"supportedEfforts"`
		DefaultEffort    string   `json:"defaultEffort"`
	}
	if json.Unmarshal(b, &raw) == nil {
		r.SupportedEfforts, r.DefaultEffort = raw.SupportedEfforts, raw.DefaultEffort
	}
	return nil
}
