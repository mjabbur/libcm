module github.com/mjabbur/libcm/bench/goja

go 1.27

require (
	github.com/dop251/goja v0.0.0-20261224144934-61795315d335
	github.com/mjabbur/libcm v0.0.0
)

require (
	github.com/dlclark/regexp2/v2 v2.11.0 // indirect
	github.com/go-sourcemap/sourcemap v2.1.3+incompatible // indirect
	github.com/google/pprof v0.0.0-20230207041349-798e818bf904 // indirect
	golang.org/x/text v0.43.0 // indirect
)

replace github.com/mjabbur/libcm => ../..
