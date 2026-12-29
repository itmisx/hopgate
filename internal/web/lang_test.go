package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestServerPagesFollowTheLanguage(t *testing.T) {
	for _, c := range []struct{ cookie, accept, want string }{
		{"", "", "无法访问 nas&lt;：7"},
		{"", "zh-CN,zh;q=0.9,en;q=0.8", "无法访问 nas&lt;：7"},
		{"", "en-US,en;q=0.9", "Cannot access nas&lt;: 7"},
		{"en", "zh-CN", "Cannot access nas&lt;: 7"},
		{"zh", "en-US", "无法访问 nas&lt;：7"},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Accept-Language", c.accept)
		if c.cookie != "" {
			r.AddCookie(&http.Cookie{Name: langCookie, Value: c.cookie})
		}
		w := httptest.NewRecorder()
		errorPage(w, r, "无法访问 %s：%v", "nas<", 7)
		if body := w.Body.String(); !strings.Contains(body, c.want) {
			t.Errorf("%q %q: got %s", c.cookie, c.accept, body)
		}
	}
	for zh, en := range english {
		if en == "" || strings.Count(zh, "%") != strings.Count(en, "%") {
			t.Errorf("%q is translated as %q", zh, en)
		}
	}
}
