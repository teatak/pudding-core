package codexaccount

import (
	"bytes"
	_ "embed"
	"encoding/base64"
	"html/template"
	"net/http"

	"golang.org/x/text/language"
)

//go:embed login_page.html
var loginPageHTML string

//go:embed pudding-mark.svg
var puddingMark []byte

var loginPage = template.Must(template.New("login").Parse(loginPageHTML))
var markURL = template.URL("data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString(puddingMark))

type LoginPageOptions struct {
	Language string
	Dev      bool
}

type loginPageCopy struct {
	locale, returnLabel    string
	connected, next        string
	cancelled, reconnect   string
	failed, expired, retry string
}

var loginPageLanguages = []loginPageCopy{
	{
		locale: "en", returnLabel: "Return to Pudding",
		connected: "ChatGPT account connected", next: "You can close this tab and continue in Pudding.",
		cancelled: "Sign-in cancelled", reconnect: "You can connect your account later from the Codex menu in Pudding.",
		failed: "Couldn’t connect to ChatGPT", expired: "This sign-in link has expired", retry: "Return to the Codex menu in Pudding to start sign-in again.",
	},
	{
		locale: "zh-CN", returnLabel: "返回 Pudding",
		connected: "ChatGPT 账号已连接", next: "你可以关闭此标签页，回到 Pudding 继续。",
		cancelled: "已取消登录", reconnect: "你可以随时在 Pudding 的 Codex 菜单中连接账号。",
		failed: "未能连接 ChatGPT", expired: "登录链接已过期", retry: "请在 Pudding 的 Codex 菜单中重新登录。",
	},
	{
		locale: "zh-TW", returnLabel: "返回 Pudding",
		connected: "已連結 ChatGPT 帳號", next: "你可以關閉此分頁，回到 Pudding 繼續。",
		cancelled: "已取消登入", reconnect: "你可以隨時在 Pudding 的 Codex 選單中連結帳號。",
		failed: "無法連結 ChatGPT 帳號", expired: "登入連結已過期", retry: "請在 Pudding 的 Codex 選單中重新登入。",
	},
	{
		locale: "ja", returnLabel: "Pudding に戻る",
		connected: "ChatGPT アカウントを連携しました", next: "このタブを閉じて、Pudding に戻れます。",
		cancelled: "ログインをキャンセルしました", reconnect: "アカウントはいつでも Pudding の Codex メニューから連携できます。",
		failed: "ChatGPT に接続できませんでした", expired: "ログインリンクの有効期限が切れました", retry: "Pudding に戻り、Codex メニューからもう一度ログインしてください。",
	},
	{
		locale: "ko", returnLabel: "Pudding으로 돌아가기",
		connected: "ChatGPT 계정이 연결되었습니다", next: "이 탭을 닫고 Pudding에서 계속할 수 있습니다.",
		cancelled: "로그인이 취소되었습니다", reconnect: "언제든지 Pudding의 Codex 메뉴에서 계정을 연결할 수 있습니다.",
		failed: "ChatGPT에 연결할 수 없습니다", expired: "로그인 링크가 만료되었습니다", retry: "Pudding으로 돌아가 Codex 메뉴에서 다시 로그인하세요.",
	},
	{
		locale: "es", returnLabel: "Volver a Pudding",
		connected: "Cuenta de ChatGPT conectada", next: "Puedes cerrar esta pestaña y continuar en Pudding.",
		cancelled: "Inicio de sesión cancelado", reconnect: "Puedes conectar tu cuenta cuando quieras desde el menú de Codex en Pudding.",
		failed: "No se pudo conectar con ChatGPT", expired: "El enlace de acceso ha caducado", retry: "Vuelve al menú de Codex en Pudding para iniciar sesión de nuevo.",
	},
	{
		locale: "de", returnLabel: "Zurück zu Pudding",
		connected: "ChatGPT-Konto verbunden", next: "Du kannst diesen Tab schließen und in Pudding fortfahren.",
		cancelled: "Anmeldung abgebrochen", reconnect: "Du kannst dein Konto jederzeit über das Codex-Menü in Pudding verbinden.",
		failed: "Verbindung mit ChatGPT fehlgeschlagen", expired: "Dieser Anmeldelink ist abgelaufen", retry: "Öffne das Codex-Menü in Pudding und melde dich erneut an.",
	},
	{
		locale: "fr", returnLabel: "Revenir à Pudding",
		connected: "Compte ChatGPT connecté", next: "Vous pouvez fermer cet onglet et continuer dans Pudding.",
		cancelled: "Connexion annulée", reconnect: "Vous pouvez connecter votre compte à tout moment depuis le menu Codex de Pudding.",
		failed: "Impossible de se connecter à ChatGPT", expired: "Ce lien de connexion a expiré", retry: "Revenez au menu Codex de Pudding pour relancer la connexion.",
	},
}

var loginLanguageMatcher = func() language.Matcher {
	tags := make([]language.Tag, len(loginPageLanguages))
	for i, copy := range loginPageLanguages {
		tags[i] = language.MustParse(copy.locale)
	}
	return language.NewMatcher(tags)
}()

func (p LoginPageOptions) write(w http.ResponseWriter, state string) {
	_, i := language.MatchStrings(loginLanguageMatcher, p.Language)
	copy := loginPageLanguages[i]
	status, title, detail := http.StatusBadRequest, copy.failed, copy.retry
	switch state {
	case "connected":
		status, title, detail = http.StatusOK, copy.connected, copy.next
	case "cancelled":
		title, detail = copy.cancelled, copy.reconnect
	case "expired":
		status, title = http.StatusGone, copy.expired
	}

	var body bytes.Buffer
	err := loginPage.Execute(&body, struct {
		Lang, State, Title, Detail, ReturnLabel string
		Mark                                    template.URL
		Dev                                     bool
	}{
		Lang: copy.locale, State: state, Title: title, Detail: detail,
		ReturnLabel: copy.returnLabel, Mark: markURL, Dev: p.Dev,
	})
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Language", copy.locale)
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src data:; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
	w.WriteHeader(status)
	_, _ = w.Write(body.Bytes())
}
