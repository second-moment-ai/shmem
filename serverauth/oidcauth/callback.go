package oidcauth

import (
	"crypto/sha256"
	"encoding/base64"
	"html"
	"net/http"
	"net/url"
	"strings"
)

// CallbackPath is the sign-in callback page: the redirect a CLI uses
// when no browser can reach the machine it runs on (over SSH, say).
// The page reads the authorization code and state from its own address,
// in the browser, and shows them as one sign-in code to paste back into
// the terminal. The server never sees the code used: the CLI exchanges
// it with its PKCE verifier, which never leaves that machine.
const CallbackPath = "/auth/callback"

// CallbackCodePrefix starts the code the callback page shows, which is
// CallbackCodePrefix + state + "." + authorization code. The state
// comes first: the CLI makes it, without dots, so the first dot after
// the prefix always ends it, whatever the provider's code contains.
const CallbackCodePrefix = "shm1."

// CallbackURL is the callback page's address on this server.
func (v *Verifier) CallbackURL() string {
	u, _ := url.Parse(v.cfg.Resource) // validated in New
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: CallbackPath}).String()
}

// CallbackHandler serves the callback page. Its address carries a live
// authorization code, so the page is never cached, sends no referrer,
// and loads nothing from anywhere: one inline script and style, pinned
// by the content security policy. The server keeps no access log; a
// proxy in front of it should leave this path's query string out of
// its own.
func (v *Verifier) CallbackHandler() http.Handler {
	name := v.cfg.Display.Name
	if name = CleanText(name, MaxNameLen); name == "" {
		u, _ := url.Parse(v.cfg.Resource)
		name = u.Host
	}
	page, scriptHash := callbackPage(name, CleanText(v.cfg.Display.AccessNote, MaxAccessNoteLen))
	csp := "default-src 'none'; style-src 'unsafe-inline'; script-src 'sha256-" + scriptHash + "'; " +
		"base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Cache-Control", "no-store")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Content-Security-Policy", csp)
		w.Write(page)
	})
}

// callbackScript builds the page from its own address, then takes the
// code out of the address bar and history.
const callbackScript = `(function(){
var q=new URLSearchParams(location.search),show=function(id){document.getElementById(id).hidden=false};
try{history.replaceState(null,"",location.pathname)}catch(e){}
document.getElementById("nojs").hidden=true;
if(q.get("error")){
var d=q.get("error_description")||q.get("error");
document.getElementById("why").textContent=d;show("denied");return}
var code=q.get("code"),state=q.get("state");
if(!code||!state||state.indexOf(".")>=0){show("empty");return}
var full="` + CallbackCodePrefix + `"+state+"."+code,box=document.getElementById("code"),btn=document.getElementById("copy"),done=document.getElementById("copied");
box.textContent=full;show("ok");
var sel=function(){var r=document.createRange();r.selectNodeContents(box);var s=getSelection();s.removeAllRanges();s.addRange(r)};
box.addEventListener("click",sel);
btn.addEventListener("click",function(){
var ok=function(){done.hidden=false};
if(navigator.clipboard&&navigator.clipboard.writeText){navigator.clipboard.writeText(full).then(ok,function(){sel();document.execCommand("copy")&&ok()})}
else{sel();document.execCommand("copy")&&ok()}})
})();`

func callbackPage(name, accessNote string) (page []byte, scriptHash string) {
	sum := sha256.Sum256([]byte(callbackScript))
	esc := html.EscapeString
	note := ""
	if accessNote != "" {
		note = `<p class="note">` + esc(accessNote) + `</p>`
	}
	var b strings.Builder
	b.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8">` +
		`<meta name="viewport" content="width=device-width,initial-scale=1">` +
		`<meta name="referrer" content="no-referrer"><title>Sign in to shmem</title><style>` +
		`:root{color-scheme:light dark;--fg:#1d1d1f;--bg:#fff;--dim:#6e6e73;--box:#f2f2f5;--accent:#2b59c3}` +
		`@media (prefers-color-scheme:dark){:root{--fg:#f5f5f7;--bg:#161618;--dim:#a1a1a6;--box:#232326;--accent:#7aa2ff}}` +
		`body{font:16px/1.5 system-ui,sans-serif;color:var(--fg);background:var(--bg);max-width:34rem;margin:3rem auto;padding:0 16px}` +
		`h1{font-size:1.4rem;margin:0 0 1rem}.dim,.note{color:var(--dim)}` +
		`#code{display:block;font:1.05rem/1.4 ui-monospace,monospace;background:var(--box);padding:1rem;border-radius:8px;word-break:break-all;user-select:all;cursor:text}` +
		`button{font:inherit;font-weight:600;margin-top:1rem;padding:.7rem 1.6rem;border:0;border-radius:8px;background:var(--accent);color:#fff;cursor:pointer}` +
		`#copied{margin-left:.8rem}</style></head><body>`)
	b.WriteString(`<div id="ok" hidden><h1>Almost done: paste this code where you started signing in</h1>` +
		`<p>To finish signing in to ` + esc(name) + `, paste it where you started: the terminal running <code>shmem login</code>, or the chat with your agent.</p>` +
		`<code id="code"></code><button id="copy" type="button">Copy code</button><span id="copied" hidden>copied ✓</span>` +
		`<p class="dim">It only works on that machine, once, for the next 10 minutes.</p></div>`)
	b.WriteString(`<div id="denied" hidden><h1>` + esc(name) + ` didn't let you in</h1>` + note +
		`<p class="dim">Nothing changed on your machine. <span id="why"></span></p></div>`)
	b.WriteString(`<div id="empty" hidden><h1>No sign-in code here</h1>` +
		`<p>This page shows a code after you sign in with <code>shmem login</code> on a machine without a browser. Run it there and open the link it prints.</p></div>`)
	b.WriteString(`<div id="nojs"><h1>Almost done: finish where you started signing in</h1>` +
		`<p>Copy the full address of this page from the address bar and paste it where you started signing in: the terminal running <code>shmem login</code>, or the chat with your agent.</p></div>`)
	b.WriteString(`<script>` + callbackScript + `</script></body></html>`)
	return []byte(b.String()), base64.StdEncoding.EncodeToString(sum[:])
}
