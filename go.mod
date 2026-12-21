module github.com/smotim/perepost

go 1.27

toolchain go1.27.5

require (
	github.com/go-telegram/bot v1.32.0
	github.com/max-messenger/max-bot-api-client-go/v2 v2.5.0
	go.yaml.in/yaml/v3 v3.0.6
	golang.org/x/sys v0.51.0
	golang.org/x/time v0.16.0
	modernc.org/sqlite v1.64.0
)

require (
	github.com/dustin/go-humanize v1.1.0 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/ncruces/go-strftime v1.2.2 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	// libc and memory: exactly the versions in modernc.org/sqlite's go.mod
	// (see "Fragile modernc.org/libc dependency" in its docs), so "go get -u"
	// must not raise them on its own.
	modernc.org/libc v1.80.1 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.12.1 // indirect
)
