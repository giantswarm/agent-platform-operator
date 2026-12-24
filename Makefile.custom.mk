##@ Development

BINARY := agent-platform-operator
CHART := helm/agent-platform-operator

SETUP_ENVTEST := go run sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.25
ENVTEST_K8S_VERSION ?= 1.35.x

# The CRDs the envtest suite installs and the protos of the kagent client
# (generate-kagent), at the versions a management cluster
# serves: the latest release, a candidate while there is no stable one, inside
# the agent-platform chart's components.kagent-crds and
# components.substrate-crds versionRange, and the
# Flux version (appVersion) of the latest flux-app release, the management
# cluster's Flux.
KAGENT_CRDS_VERSION := 2.0.0-rc.2
SUBSTRATE_CRDS_VERSION := 2.0.0-rc.3
FLUX_VERSION := v2.7.5
ENVTEST_CRDS_DIR := internal/controller/testdata/crds

.PHONY: build-linux-amd64
build-linux-amd64: ## Build the linux/amd64 binary the Dockerfile expects.
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s $(LDFLAGS)" -o $(BINARY)-linux-amd64 .

.PHONY: docker-build
docker-build: build-linux-amd64 ## Build a local dev image (TAG=agent-platform-operator:dev).
	docker build --build-arg TARGETOS=linux --build-arg TARGETARCH=amd64 -t $(or $(TAG),agent-platform-operator:dev) .

.PHONY: envtest-crds
envtest-crds: ## Write the kagent, Substrate and Flux CRDs the envtest suite installs into testdata, at the pins above (needs helm, yq, curl).
	hack/fetch-envtest-crds.sh $(ENVTEST_CRDS_DIR) $(KAGENT_CRDS_VERSION) $(SUBSTRATE_CRDS_VERSION) $(FLUX_VERSION)

# The kagent.api.v1 services the operator calls, with the messages they import.
KAGENT_PROTO_FILES := common runtime sessions system

.PHONY: generate-kagent
generate-kagent: ## Refresh the protos under hack/kagent-proto from the kagent and Substrate releases pinned above and regenerate internal/kagent/gen (needs buf, protoc-gen-go, protoc-gen-go-grpc).
	@tmp=$$(mktemp -d) && trap 'rm -rf "$$tmp"' EXIT \
	  && git clone -q --depth 1 --branch v$(KAGENT_CRDS_VERSION) https://github.com/giantswarm/kagent-upstream.git $$tmp/kagent \
	  && git clone -q --depth 1 --branch v$(SUBSTRATE_CRDS_VERSION) https://github.com/giantswarm/substrate.git $$tmp/substrate \
	  && for f in $(KAGENT_PROTO_FILES); do cp $$tmp/kagent/proto/kagent/api/v1/$$f.proto hack/kagent-proto/kagent/api/v1/ || exit 1; done \
	  && cp $$tmp/substrate/api/ateapi/v1/ateapi.proto hack/kagent-proto/api/ateapi/v1/
	cd hack/kagent-proto && PATH="$$(go env GOPATH)/bin:$$PATH" buf generate
	go run golang.org/x/tools/cmd/goimports@v0.50.0 -local github.com/giantswarm/agent-platform-operator -w internal/kagent/gen

.PHONY: test-envtest
test-envtest: ## Run the envtest-backed tests against a real kube-apiserver (downloads one via setup-envtest; needs helm).
	KUBEBUILDER_ASSETS="$$($(SETUP_ENVTEST) use $(ENVTEST_K8S_VERSION) -p path)" \
		go test ./... -run Envtest -count=1 -v

##@ Helm

.PHONY: helm-lint
helm-lint: ## Lint the chart.
	helm lint $(CHART)

.PHONY: helm-template
helm-template: ## Render the chart with defaults.
	helm template agent-platform-operator $(CHART)
