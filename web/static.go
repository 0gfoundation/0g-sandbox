package web

import "embed"

//go:embed dashboard.html
var DashboardHTML []byte

//go:embed user.html
var UserHTML []byte

//go:embed ethers.umd.min.js
var EthersJS []byte

//go:embed logo.svg
var LogoSVG []byte

// AccountFiles is the account broker's page. The stand-in and its fixtures next to it are for building the page and are not part of the binary.
//
//go:embed account/index.html account/account.js account/lib.js account/account.css
var AccountFiles embed.FS
