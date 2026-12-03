# make: cross-compile for the FreeBSD host. make deploy: back up, install the
# binary and this repo's playbook, run the playbook. Steps: docs/deploy.md.
HOST   ?= edge.lemniskett.moe
GOOS   ?= freebsd
GOARCH ?= amd64
APP    ?= /data/srv/apps/angelcloud-runner.service
BIN    := angelcloud-runner
TMP    := /tmp/angelcloud-runner-deploy

.PHONY: all deploy

all:
	GOOS=$(GOOS) GOARCH=$(GOARCH) CGO_ENABLED=0 go build -o $(BIN) .

deploy: all
	ssh $(HOST) 'rm -rf $(TMP) && mkdir -m 0700 $(TMP)'
	ssh $(HOST) 'mkdir -m 0700 $(TMP)/kmod $(TMP)/kmod/freebsd'
	scp -q $(BIN) deploy/angelcloud-runner.service/ansible.yaml $(HOST):$(TMP)/
	scp -q kmod/Makefile kmod/mac_angelcloud.c $(HOST):$(TMP)/kmod/
	scp -q kmod/freebsd/* $(HOST):$(TMP)/kmod/freebsd/
	printf '%s\n' "$$REMOTE" | ssh $(HOST) 'sudo sh -s'

define REMOTE
set -eu
A=$(APP)
K=$$A/data/backup-$$(date -u +%Y%m%dT%H%M%SZ)
mkdir -p -m 0700 "$$K"
bk() { [ ! -e "$$1" ] || cp -p "$$1" "$$K/"; }
bk "$$A/bin/$(BIN)"
bk "$$A/ansible.yaml"
echo "backup: $$K"
install -m 0755 -o root -g wheel $(TMP)/$(BIN) "$$A/bin/$(BIN)"
install -m 0644 -o root -g wheel $(TMP)/ansible.yaml "$$A/ansible.yaml"
install -d -m 0755 -o root -g wheel "$$A/kmod"
install -m 0644 -o root -g wheel $(TMP)/kmod/Makefile $(TMP)/kmod/mac_angelcloud.c "$$A/kmod/"
install -d -m 0755 -o root -g wheel "$$A/kmod/freebsd"
install -m 0644 -o root -g wheel $(TMP)/kmod/freebsd/* "$$A/kmod/freebsd/"
rm -rf $(TMP)
cd "$$A"
ansible-playbook ansible.yaml
service angelcloud_runner status
endef
export REMOTE
