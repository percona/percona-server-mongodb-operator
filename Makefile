NAME ?= percona-server-mongodb-operator
IMAGE_TAG_OWNER ?= perconalab
SED := $(shell command -v gsed || command -v sed)
IMAGE_TAG_BASE ?= $(IMAGE_TAG_OWNER)/$(NAME)
VERSION ?= $(shell git rev-parse --abbrev-ref HEAD | $(SED) -e 's^/^-^g; s^[.]^-^g;' | tr '[:upper:]' '[:lower:]')
IMAGE ?= $(IMAGE_TAG_BASE):$(VERSION)
DEPLOYDIR = ./deploy

ENVTEST_K8S_VERSION = 1.31
ENVTEST_VERSION ?= release-0.23

all: build

help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

generate: controller-gen mockgen go-fix check-deadcode ## Generate CRDs and RBAC files
	go generate ./...
	$(CONTROLLER_GEN) crd:maxDescLen=0,allowDangerousTypes=true rbac:roleName=$(NAME) webhook paths="./..." output:crd:artifacts:config=config/crd/bases  ## Generate WebhookConfiguration, Role and CustomResourceDefinition objects.
	$(CONTROLLER_GEN) object paths="./..." ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.

.PHONY: go-fix
go-fix: ## Run go fix on all packages
	go fix ./...

$(DEPLOYDIR)/crd.yaml: kustomize generate
	$(KUSTOMIZE) build config/crd/ > $(DEPLOYDIR)/crd.yaml
	cp $(DEPLOYDIR)/crd.yaml ./e2e-tests/version-service/conf/crd.yaml

.PHONY: $(DEPLOYDIR)/operator.yaml
$(DEPLOYDIR)/operator.yaml:
	$(SED) -i "/^      containers:/,/^        image:/{s#image: .*#image: $(IMAGE)#}" deploy/operator.yaml

.PHONY: $(DEPLOYDIR)/cw-operator.yaml
$(DEPLOYDIR)/cw-operator.yaml:
	$(SED) -i "/^      containers:/,/^        image:/{s#image: .*#image: $(IMAGE)#}" deploy/cw-operator.yaml

$(DEPLOYDIR)/bundle.yaml: $(DEPLOYDIR)/crd.yaml $(DEPLOYDIR)/rbac.yaml $(DEPLOYDIR)/operator.yaml  ## Generate deploy/bundle.yaml
	cat $(DEPLOYDIR)/crd.yaml > $(DEPLOYDIR)/bundle.yaml; echo "---" >> $(DEPLOYDIR)/bundle.yaml; cat $(DEPLOYDIR)/rbac.yaml >> $(DEPLOYDIR)/bundle.yaml; echo "---" >> $(DEPLOYDIR)/bundle.yaml; cat $(DEPLOYDIR)/operator.yaml >> $(DEPLOYDIR)/bundle.yaml

$(DEPLOYDIR)/cw-bundle.yaml: $(DEPLOYDIR)/crd.yaml $(DEPLOYDIR)/cw-rbac.yaml $(DEPLOYDIR)/cw-operator.yaml  ## Generate deploy/cw-bundle.yaml
	cat $(DEPLOYDIR)/crd.yaml > $(DEPLOYDIR)/cw-bundle.yaml; echo "---" >> $(DEPLOYDIR)/cw-bundle.yaml; cat $(DEPLOYDIR)/cw-rbac.yaml >> $(DEPLOYDIR)/cw-bundle.yaml; echo "---" >> $(DEPLOYDIR)/cw-bundle.yaml; cat $(DEPLOYDIR)/cw-operator.yaml >> $(DEPLOYDIR)/cw-bundle.yaml

manifests: $(DEPLOYDIR)/crd.yaml $(DEPLOYDIR)/bundle.yaml $(DEPLOYDIR)/cw-bundle.yaml ## Put generated manifests to deploy directory

##@ E2E Tests

# Run a single e2e test via pytest (native Python or bash wrapper).
# Usage: make e2e-test TEST=init-deploy
# Optional: REPORT_OPTS=... to override HTML/JUnit/Allure report flags
# Optional: ALLURE_RESULTS_DIR=... to write Allure results elsewhere (for example one folder per test)
ALLURE_RESULTS_DIR ?= e2e-tests/allure-results
REPORT_OPTS ?= --html=e2e-tests/reports/$(TEST).html --junitxml=e2e-tests/reports/$(TEST).xml --alluredir=$(ALLURE_RESULTS_DIR)

.PHONY: e2e-test
e2e-test: uv ## Run a single e2e test via pytest (TEST=<name>)
ifndef TEST
	$(error TEST is required. Usage: make e2e-test TEST=init-deploy)
endif
	mkdir -p e2e-tests/reports e2e-tests/logs
	@if ls e2e-tests/$(TEST)/test_*.py 1>/dev/null 2>&1; then \
		$(UV) run pytest e2e-tests/$(TEST)/ $(REPORT_OPTS); \
	else \
		$(UV) run pytest e2e-tests/test_pytest_wrapper.py --test-name=$(TEST) $(REPORT_OPTS); \
	fi

.PHONY: allure-report
allure-report: ## Open the Allure report for the collected e2e results (needs the allure CLI)
	$(if $(ALLURE_RESULTS_DIR),,$(error ALLURE_RESULTS_DIR is empty))
	@command -v allure >/dev/null || { echo "allure not found: install the Allure 2 CLI (https://allurereport.org/docs/install/)"; exit 1; }
	@if [ -d e2e-tests/allure-report/history ]; then \
		rm -rf $(ALLURE_RESULTS_DIR)/history; \
		cp -R e2e-tests/allure-report/history $(ALLURE_RESULTS_DIR)/history; \
	fi
	allure generate --clean -o e2e-tests/allure-report $(ALLURE_RESULTS_DIR)
	allure open e2e-tests/allure-report

##@ Build

.PHONY: build
build: generate ## Build docker image for operator
	VERSION=$(VERSION) IMAGE=$(IMAGE) ./e2e-tests/build

##@ Deployment

install: manifests ## Install CRDs, rbac
	kubectl apply --server-side -f $(DEPLOYDIR)/crd.yaml
	kubectl apply -f $(DEPLOYDIR)/rbac.yaml

uninstall: manifests ## Uninstall CRDs, rbac
	kubectl delete -f $(DEPLOYDIR)/crd.yaml
	kubectl delete -f $(DEPLOYDIR)/rbac.yaml

.PHONY: deploy
deploy: ## Deploy operator
	yq eval '(.spec.template.spec.containers[] | select(.name=="percona-server-mongodb-operator")).image = "$(IMAGE)"' $(DEPLOYDIR)/operator.yaml \
		| yq eval '(.spec.template.spec.containers[] | select(.name=="percona-server-mongodb-operator").env[] | select(.name=="LOG_LEVEL")).value="DEBUG"' - \
		| yq eval '(.spec.template.spec.containers[] | select(.name=="percona-server-mongodb-operator").env[] | select(.name=="DISABLE_TELEMETRY")).value="true"' - \
		| kubectl apply -f -

undeploy: ## Undeploy operator
	kubectl delete -f $(DEPLOYDIR)/operator.yaml

test: envtest generate ## Run tests.
	DISABLE_TELEMETRY=true KUBEBUILDER_ASSETS="$(shell $(ENVTEST) --arch=amd64 use $(ENVTEST_K8S_VERSION) -p path)" go test ./... -shuffle=on -coverprofile cover.out

py-deps: uv ## Install e2e-tests Python dependencies
	$(UV) sync --locked

py-update-deps: uv ## Update e2e-tests Python dependencies
	$(UV) lock --upgrade

PY_DIRS = e2e-tests/ installers/olm/e2e-tests/

py-fmt: uv ## Format and organize imports in e2e-tests
	$(UV) run ruff check --select I --fix $(PY_DIRS)
	$(UV) run ruff format $(PY_DIRS)

# --noconftest: the e2e conftest talks to a cluster; harness unit tests need none.
py-unit: uv ## Run the e2e harness unit tests (no cluster needed)
	$(UV) run pytest --noconftest -p no:cacheprovider e2e-tests/lib/tests

# MYPYPATH: the OLM tests import the shared harness (lib.*) from e2e-tests/.
py-check: uv py-setup-plan ## Run ruff, mypy and the fixture check on e2e-tests
	$(UV) run ruff check $(PY_DIRS)
	$(UV) run mypy e2e-tests/
	MYPYPATH=e2e-tests $(UV) run mypy installers/olm/e2e-tests/

# -p no:dependency: pytest-dependency would skip dependent tests before their fixtures resolve.
SETUP_PLAN = $(UV) run pytest --setup-plan -q -p no:cacheprovider -p no:dependency
py-setup-plan: uv ## Check that every test's fixtures exist (no cluster needed)
	$(SETUP_PLAN) e2e-tests/
	PYTHONPATH=e2e-tests:installers/olm/e2e-tests $(SETUP_PLAN) -p conftest installers/olm/e2e-tests/

# go-get-tool will 'go get' any package $2 and install it to $1.
PROJECT_DIR := $(shell dirname $(abspath $(lastword $(MAKEFILE_LIST))))
define go-get-tool
@[ -f $(1) ] || { \
set -e ;\
TMP_DIR=$$(mktemp -d) ;\
cd $$TMP_DIR ;\
go mod init tmp ;\
echo "Downloading $(2)" ;\
GOBIN=$(PROJECT_DIR)/bin go install $(2) ;\
rm -rf $$TMP_DIR ;\
}
endef

CONTROLLER_GEN = $(shell pwd)/bin/controller-gen
controller-gen: ## Download controller-gen locally if necessary.
	$(call go-get-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen@v0.19.0)

KUSTOMIZE = $(shell pwd)/bin/kustomize
kustomize: ## Download kustomize locally if necessary.
	$(call go-get-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v4@v4.5.3)

ENVTEST = $(shell pwd)/bin/setup-envtest
envtest: ## Download envtest-setup locally if necessary.
	$(call go-get-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest@$(ENVTEST_VERSION))

SWAGGER = $(shell pwd)/bin/swagger
swagger: ## Download swagger locally if necessary.
	$(call go-get-tool,$(SWAGGER),github.com/go-swagger/go-swagger/cmd/swagger@latest)

MOCKGEN = $(shell pwd)/bin/mockgen
mockgen: ## Download mockgen locally if necessary.
	$(call go-get-tool,$(MOCKGEN), github.com/golang/mock/mockgen@latest)

check-deadcode: ## Report functions unreachable from main or from tests.
	go run golang.org/x/tools/cmd/deadcode@latest -test ./...

UV = $(shell pwd)/bin/uv
uv: ## Download uv locally if necessary.
	@[ -f $(UV) ] || { \
	set -e ;\
	curl -LsSf https://astral.sh/uv/install.sh | UV_INSTALL_DIR=$(PROJECT_DIR)/bin sh ;\
	}
update-version:
	echo $(NEXT_VER) > pkg/version/version.txt


_e2e_image_vars := IMAGE_OPERATOR IMAGE_BACKUP IMAGE_PMM_CLIENT IMAGE_PMM_SERVER \
	IMAGE_LOGCOLLECTOR IMAGE_SEARCH IMAGE_CLUSTERSYNC
$(foreach v,$(_e2e_image_vars),$(eval _saved_$(v) := $$($(v))))

# Prepare release
include e2e-tests/release_versions
$(foreach v,$(_e2e_image_vars),$(eval e2e-test: $(v) := $$(_saved_$(v))))
CERT_MANAGER_VER := $(shell grep -Eo "cert-manager v.*" go.mod|grep -Eo "[0-9]+\.[0-9]+\.[0-9]+")
release: manifests
	$(SED) -i "s/\"CERT_MANAGER_VER\": \".*\"/\"CERT_MANAGER_VER\": \"$(CERT_MANAGER_VER)\"/" e2e-tests/conftest.py
	echo "$(VERSION)" > pkg/version/version.txt
	$(SED) -i \
		-e "s/crVersion: .*/crVersion: $(VERSION)/" \
		-e "/^spec:/,/^  image:/{s#image: .*#image: $(IMAGE_MONGOD83)#}" deploy/cr-minimal.yaml
	$(SED) -i \
		-e "s/crVersion: .*/crVersion: $(VERSION)/" \
		-e "/^spec:/,/^  image:/{s#image: .*#image: $(IMAGE_MONGOD83)#}" \
		-e "/^  backup:/,/^    image:/{s#image: .*#image: $(IMAGE_BACKUP)#}" \
		-e "s#initImage: .*#initImage: $(IMAGE)#g" \
		-e "/^  logcollector:/,/^    image:/{s#image: .*#image: $(IMAGE_LOGCOLLECTOR)#}" \
		-e "/^#  search:/,/^    image:/{s#image: .*#image: $(IMAGE_SEARCH)#}" \
		-e "/^  pmm:/,/^    image:/{s#image: .*#image: $(IMAGE_PMM_CLIENT)#}" deploy/cr.yaml
	$(SED) -i "s|perconalab/percona-server-mongodb-operator:main-mongod8.3|$(IMAGE_MONGOD83)|g" pkg/psmdb/mongos_test.go
	$(SED) -i "s|image: .*percona-clustersync-mongodb.*|image: $(IMAGE_CLUSTERSYNC)|g" deploy/clustersync.yaml

# Prepare main branch after release
MAJOR_VER := $(shell grep -oE "crVersion: .*" deploy/cr.yaml|grep -oE "[0-9]+\.[0-9]+\.[0-9]+"|cut -d'.' -f1)
MINOR_VER := $(shell grep -oE "crVersion: .*" deploy/cr.yaml|grep -oE "[0-9]+\.[0-9]+\.[0-9]+"|cut -d'.' -f2)
NEXT_VER ?= $(MAJOR_VER).$$(($(MINOR_VER) + 1)).0
.PHONY: after-release after-release-versions
after-release: update-version after-release-versions manifests update-upgrade-consistency-test
	$(SED) -i \
		-e "s/crVersion: .*/crVersion: $(NEXT_VER)/" \
		-e "/^spec:/,/^  image:/{s#image: .*#image: perconalab/percona-server-mongodb-operator:main-mongod8.3#}" deploy/cr-minimal.yaml
	$(SED) -i \
		-e "s/crVersion: .*/crVersion: $(NEXT_VER)/" \
		-e "/^spec:/,/^  image:/{s#image: .*#image: perconalab/percona-server-mongodb-operator:main-mongod8.3#}" \
		-e "/^  backup:/,/^    image:/{s#image: .*#image: perconalab/percona-server-mongodb-operator:main-backup#}" \
		-e "s#initImage: .*#initImage: perconalab/percona-server-mongodb-operator:main#g" \
		-e "/^  logcollector:/,/^    image:/{s#image: .*#image: perconalab/fluentbit:main-logcollector#}" \
		-e "/^#  search:/,/^    image:/{s#image: .*#image: perconalab/percona-server-mongodb-operator:main-mongot#}" \
		-e "/^  pmm:/,/^    image:/{s#image: .*#image: perconalab/pmm-client:3-dev-latest#}" deploy/cr.yaml
	$(SED) -i "s|$(IMAGE_MONGOD83)|perconalab/percona-server-mongodb-operator:main-mongod8.3|g" pkg/psmdb/mongos_test.go
	$(SED) -i "s|image: .*percona-clustersync-mongodb.*|image: perconalab/percona-clustersync-mongodb:latest|g" deploy/clustersync.yaml

after-release-versions:
	$(SED) -i \
		-e "s#^IMAGE_OPERATOR=.*#IMAGE_OPERATOR=perconalab/percona-server-mongodb-operator:main#" \
		-e "s#^IMAGE_MONGOD83=.*#IMAGE_MONGOD83=perconalab/percona-server-mongodb-operator:main-mongod8.3#" \
		-e "s#^IMAGE_MONGOD80=.*#IMAGE_MONGOD80=perconalab/percona-server-mongodb-operator:main-mongod8.0#" \
		-e "s#^IMAGE_MONGOD70=.*#IMAGE_MONGOD70=perconalab/percona-server-mongodb-operator:main-mongod7.0#" \
		-e "s#^IMAGE_BACKUP=.*#IMAGE_BACKUP=perconalab/percona-server-mongodb-operator:main-backup#" \
		-e "s#^IMAGE_PMM_CLIENT=.*#IMAGE_PMM_CLIENT=perconalab/pmm-client:3-dev-latest#" \
		-e "s#^IMAGE_PMM_SERVER=.*#IMAGE_PMM_SERVER=perconalab/pmm-server:3-dev-latest#" \
		-e "s#^IMAGE_LOGCOLLECTOR=.*#IMAGE_LOGCOLLECTOR=perconalab/fluentbit:main-logcollector#" \
		-e "s#^IMAGE_SEARCH=.*#IMAGE_SEARCH=$(IMAGE_TAG_BASE):main-mongot#" \
		-e "s#^IMAGE_CLUSTERSYNC=.*#IMAGE_CLUSTERSYNC=perconalab/percona-clustersync-mongodb:latest#" \
		e2e-tests/release_versions

# Automates file versions but generation/new fields still need to be updated manually in the compare files.
.PHONY: update-upgrade-consistency-test
update-upgrade-consistency-test: SHELL := /bin/bash
update-upgrade-consistency-test:
	@test -n "$(NEXT_VER)" || \
		(echo "Usage: make $@ NEXT_VER=1.24.0"; exit 1)
	@set -eu; \
	for test in \
		e2e-tests/upgrade-consistency \
		e2e-tests/upgrade-consistency-sharded-tls; do \
		echo "Updating $$test..."; \
		cd "$$test"; \
		versions=($$(grep -oE '[0-9]+\.[0-9]+\.[0-9]+' run | awk '!seen[$$0]++')); \
		v1="$${versions[0]}"; \
		v2="$${versions[1]}"; \
		v3="$${versions[2]}"; \
		next="$(NEXT_VER)"; \
		s1="$${v1//./}"; \
		s2="$${v2//./}"; \
		s3="$${v3//./}"; \
		next_suffix="$${next//./}"; \
		copy_compare_files() { \
			source_suffix="$$1"; \
			target_suffix="$$2"; \
			source_version="$$3"; \
			target_version="$$4"; \
			for file in compare/*-"$$source_suffix"*.yml; do \
				[[ -e "$$file" ]] || continue; \
				new_file="$${file/-$$source_suffix/-$$target_suffix}"; \
				cp "$$file" "$$new_file"; \
				sed -i.bak \
					-e "s/$$source_version/$$target_version/g" \
					-e "s/-$$source_suffix/-$$target_suffix/g" \
					"$$new_file"; \
			done; \
		}; \
		if [[ "$${v3%.*}" == "$${next%.*}" ]]; then \
			echo "  Patch release: $$v3 -> $$next"; \
			echo "  Removing compare files for $$v3"; \
			echo "  Copying compare files: $$s3 -> $$next_suffix"; \
			copy_compare_files "$$s3" "$$next_suffix" "$$v3" "$$next"; \
			rm -f compare/*-"$$s3"*.yml; \
			find . -type f \( -name run -o -path './conf/*.yml' \) \
				-exec sed -i.bak \
					-e "s/$$v3/$$next/g" \
					-e "s/-$$s3/-$$next_suffix/g" {} +; \
		else \
			echo "  Minor release:"; \
			echo "    $$v1 -> $$v2"; \
			echo "    $$v2 -> $$v3"; \
			echo "    $$v3 -> $$next"; \
			echo "  Removing compare files for $$v1"; \
			echo "  Copying compare files: $$s3 -> $$next_suffix"; \
			copy_compare_files "$$s3" "$$next_suffix" "$$v3" "$$next"; \
			rm -f compare/*-"$$s1"*.yml; \
			find . -type f \( -name run -o -path './conf/*.yml' \) \
				-exec sed -i.bak \
					-e "s/$$v3/__UPGRADE_V3__/g" \
					-e "s/$$v2/$$v3/g" \
					-e "s/$$v1/$$v2/g" \
					-e "s/__UPGRADE_V3__/$$next/g" \
					-e "s/-$$s3/-__UPGRADE_S3__/g" \
					-e "s/-$$s2/-$$s3/g" \
					-e "s/-$$s1/-$$s2/g" \
					-e "s/-__UPGRADE_S3__/-$$next_suffix/g" {} +; \
		fi; \
		find . -name '*.bak' -delete; \
		cd - >/dev/null; \
	done

VS_BRANCH ?= main
VS_CLIENT_DIR = ./pkg/versionservice/client
version-service-client: swagger
	curl -fL https://raw.githubusercontent.com/Percona-Lab/percona-version-service/$(VS_BRANCH)/api/version.swagger.yaml \
		--output ./version.swagger.yaml
	$(SWAGGER) validate ./version.swagger.yaml
	rm -rf $(VS_CLIENT_DIR)
	$(SWAGGER) generate client \
		-f ./version.swagger.yaml \
		-c $(VS_CLIENT_DIR)/ \
		-m $(VS_CLIENT_DIR)/models
	rm ./version.swagger.yaml
