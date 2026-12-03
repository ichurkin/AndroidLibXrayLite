#!/bin/bash

go version
export GOTOOLCHAIN=go1.25.7
echo "GOTOOLCHAIN: $GOTOOLCHAIN"
export PATH="$(go env GOPATH)/bin:$PATH"

export GOTOOLCHAIN=go1.25.7

MOBILE_REV=140407bcbffc14fc9b0903800a8490207d4e2164

go install golang.org/x/mobile/cmd/gomobile@$MOBILE_REV
go install golang.org/x/mobile/cmd/gobind@$MOBILE_REV

go get -tool golang.org/x/mobile/cmd/gobind@$MOBILE_REV

go get \
  golang.org/x/crypto@v0.47.0 \
  golang.org/x/mobile@v0.0.0-20260204172633-1dceadbbeea3 \
  golang.org/x/net@v0.49.0 \
  golang.org/x/sync@v0.19.0 \
  golang.org/x/sys@v0.40.0 \
  golang.org/x/text@v0.33.0

#gomobile init

go mod tidy -v

gomobile version
go version -m "$(which gomobile)"
go version -m "$(which gobind)"

gomobile bind -v \
  -androidapi 21 \
  -trimpath \
  -ldflags="\
    -s -w \
    -buildid= \
    -checklinkname=0 \
    -linkmode=external \
    -extldflags '-Wl,-z,max-page-size=16384 -Wl,-z,common-page-size=16384' \
  " \
  ./