package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"golang.org/x/time/rate"
)

func TestSafeRedirect(t *testing.T) {
	for redirect, expected := range map[string]string{
		"":                    "/",
		"/":                   "/",
		"/panel?x=1":          "/panel?x=1",
		"/panel/edit/content": "/panel/edit/content",
		"//evil.com":          "/",
		"///evil.com":         "/",
		`/\evil.com`:          "/",
		"https://evil.com":    "/",
		"javascript:alert(1)": "/",
		"/\t/evil.com":        "/",
		"evil.com":            "/",
	} {
		r := httptest.NewRequest("GET", "/panel/logout?redirect="+url.QueryEscape(redirect), nil)
		assert.Equal(t, expected, safeRedirect(r), redirect)
	}
}

func TestLoginRateLimit(t *testing.T) {
	s := newTestServer(t)
	s.loginLimiter = rate.NewLimiter(0, 1)

	for _, status := range []int{http.StatusUnauthorized, http.StatusTooManyRequests} {
		r := httptest.NewRequest("POST", loginPath, strings.NewReader("username=a&password=b"))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		s.loginPost(w, r)
		assert.Equal(t, status, w.Code)
	}
}
