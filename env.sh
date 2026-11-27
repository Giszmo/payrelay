# source before go commands: Go 1.25 toolchain and module cache live on /work
export HOME=/root GOPATH=/work/carol/gopath GOCACHE=/work/carol/gocache GOTOOLCHAIN=auto
export PATH=/work/carol/gopath/pkg/mod/golang.org/toolchain@v0.0.1-go1.25.0.linux-amd64/bin:/usr/local/go/bin:$PATH
