// Package certs embeds the root certificate MAX needs. It lives next to the
// file so that the path README tells users to download stays the same.
package certs

import _ "embed"

// RussianRoot is the Russian Trusted Root CA of the Ministry of Digital
// Development (SHA-256 D2:6D:2D:02:…:CA:8E:CF:31, valid until 2032). Since
// July 2026 the MAX API at platform-api2.max.ru presents a certificate issued
// under it, and no standard trust store includes it.
//
//go:embed russian_trusted_root_ca.pem
var RussianRoot []byte
