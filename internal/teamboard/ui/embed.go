package ui

import _ "embed"

//go:embed index.html
var uiHTML string

//go:embed styles.css
var uiCSS []byte

//go:embed app.js
var uiJS []byte
