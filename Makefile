# Voxl Control: daemon (Go) and menu bar app (Swift).
#   make dev        build the app, put it in ~/Applications and (re)open it
#   make agent      build and install the service, then reload it
#   make install    test, agent and dev
#   make test       daemon tests
# Nothing here deletes files: bundles are overlaid with ditto.
APP      := $(HOME)/Applications/Voxl Control.app
BUNDLE   := build/Voxl Control.app
BIN      := $(HOME)/.local/bin/voxl-tsnet
AGENT    := com.roundrect.voxl-tsnet
PLIST    := $(HOME)/Library/LaunchAgents/$(AGENT).plist
# First Developer ID on this Mac, else ad-hoc. Override in Makefile.config.
-include Makefile.config
SIGN_ID  ?= $(shell security find-identity -v -p codesigning | awk '/Developer ID Application/{print $$2; exit}')
SIGN     := $(if $(SIGN_ID),$(SIGN_ID),-)

.PHONY: dev install daemon app bundle agent test

test:
	cd daemon && go vet ./... && go test -race ./...

daemon:
	mkdir -p build
	cd daemon && go build -trimpath -o ../build/voxl-tsnet .
	codesign --force --timestamp=none --identifier com.roundrect.voxl-tsnet -s "$(SIGN)" build/voxl-tsnet

app:
	cd app && swift build -c release

bundle: app
	mkdir -p "$(BUNDLE)/Contents/MacOS"
	cp app/.build/release/VoxlControl "$(BUNDLE)/Contents/MacOS/"
	cp app/Resources/Info.plist "$(BUNDLE)/Contents/"
	codesign --force --timestamp=none --options runtime -s "$(SIGN)" "$(BUNDLE)"

dev: bundle
	-pkill -x VoxlControl
	mkdir -p "$(HOME)/Applications"
	ditto "$(BUNDLE)" "$(APP)"
	sleep 1
	open "$(APP)"

agent: daemon
	mkdir -p "$(HOME)/.local/bin"
	cp build/voxl-tsnet "$(BIN).new"
	mv "$(BIN).new" "$(BIN)"
	sed "s|@HOME@|$(HOME)|g" daemon/$(AGENT).plist.in > "$(PLIST)"
	-launchctl bootout gui/$$(id -u)/$(AGENT)
	for i in 1 2 3 4 5 6 7 8 9 10; do sleep 1; launchctl bootstrap gui/$$(id -u) "$(PLIST)" && exit 0; done; exit 1

install: test agent dev
