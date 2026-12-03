#Walrus CLI: сборка, установка и проверки.
#
#make build                          -> ./walrus
#make install                        -> $(BINDIR)/walrus + сценарии в $(DATADIR)
#make install BINDIR=/usr/local/bin  -> конкретный каталог
#make dist                           -> dist/walrus-<os>-<arch>.tar.gz
#make test

GO ?= go
BIN := walrus
BINDIR ?= $(shell $(GO) env GOBIN)
ifeq ($(BINDIR),)
BINDIR := $(shell $(GO) env GOPATH)/bin
endif
DATADIR ?= $(shell dirname "$(BINDIR)")/share/walrus
DISTDIR ?= dist
GOOS ?= $(shell $(GO) env GOOS)
GOARCH ?= $(shell $(GO) env GOARCH)
DISTNAME := $(BIN)-$(GOOS)-$(GOARCH)

.PHONY: build install dist test fmt vet clean

build:
	CGO_ENABLED=0 $(GO) build -trimpath -o $(BIN) ./cmd/walrus

install:
	install -d "$(BINDIR)" "$(DATADIR)/scenarios"
	CGO_ENABLED=0 $(GO) build -trimpath -o "$(BINDIR)/$(BIN)" ./cmd/walrus
	cp -R scenarios/. "$(DATADIR)/scenarios/"

dist:
	install -d "$(DISTDIR)/$(DISTNAME)/bin" \
		"$(DISTDIR)/$(DISTNAME)/share/walrus/scenarios"
	CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) $(GO) build -trimpath \
		-o "$(DISTDIR)/$(DISTNAME)/bin/$(BIN)" ./cmd/walrus
	cp -R scenarios/. "$(DISTDIR)/$(DISTNAME)/share/walrus/scenarios/"
	tar -C "$(DISTDIR)" -czf "$(DISTDIR)/$(DISTNAME).tar.gz" "$(DISTNAME)"
	rm -rf "$(DISTDIR)/$(DISTNAME)"

test:
	$(GO) test ./... -count=1

fmt:
	$(GO) fmt ./...

vet:
	$(GO) vet ./...

clean:
	rm -f $(BIN)
	rm -rf $(DISTDIR)
