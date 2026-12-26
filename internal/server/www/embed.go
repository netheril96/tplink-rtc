package www

import (
	"embed"
	"html/template"
)

// FS contains the embedded lightweight PWA static assets and login template.
//
//go:embed manifest.webmanifest icon.svg icon-180.png icon-192.png icon-512.png index.html app.css live_view.js playback_view.js stream.html player.js playback.html playback.js login.html
var FS embed.FS

var loginTmpl = template.Must(template.ParseFS(FS, "login.html"))

// LoginTemplate returns the embedded login page HTML template suitable for
// passing to auth.WithLoginTemplate.
func LoginTemplate() *template.Template {
	return loginTmpl
}
