ARG BASE_IMAGE=ubi10

FROM --platform=${BUILDPLATFORM} golang:1.27 AS go_builder
WORKDIR /go/src/github.com/percona/percona-server-mongodb-operator

COPY go.mod go.sum ./
COPY cmd/mongodb-healthcheck/logger/lumberjack ./cmd/mongodb-healthcheck/logger/lumberjack
RUN go mod download

ARG GIT_COMMIT
ARG GIT_BRANCH
ARG BUILD_TIME
# Linker flags only. -trimpath is a go build flag and is always set below.
ARG GO_LDFLAGS="-w -s"
ARG GOOS=linux
ARG TARGETARCH
ARG CGO_ENABLED=0

COPY . .

# go build records the git state in the binaries (vcs.* and the module version).
# .dockerignore leaves tracked files out of the context, so git would see them as
# deleted and mark every build as modified (+dirty). Restore them from .git, and
# do not count untracked files, such as the results/ that CI writes.
RUN if [ -d .git ]; then \
        git config status.showUntrackedFiles no \
        && git ls-files --deleted -z | xargs -0 -r git checkout -- ; \
    fi

RUN mkdir -p build/_output/bin \
    && GOOS=$GOOS GOARCH=${TARGETARCH} CGO_ENABLED=$CGO_ENABLED \
       go build -trimpath -ldflags "$GO_LDFLAGS -X main.GitCommit=$GIT_COMMIT -X main.GitBranch=$GIT_BRANCH -X main.BuildTime=$BUILD_TIME" \
           -o build/_output/bin/percona-server-mongodb-operator \
               ./cmd/manager \
    && cp -r build/_output/bin/percona-server-mongodb-operator /usr/local/bin/percona-server-mongodb-operator
RUN GOOS=$GOOS GOARCH=${TARGETARCH} CGO_ENABLED=$CGO_ENABLED \
       go build -trimpath -ldflags "$GO_LDFLAGS -X main.GitCommit=$GIT_COMMIT -X main.GitBranch=$GIT_BRANCH" \
           -o build/_output/bin/mongodb-healthcheck \
               ./cmd/mongodb-healthcheck \
    && cp -r build/_output/bin/mongodb-healthcheck /usr/local/bin/mongodb-healthcheck
RUN cp -r $GOPATH/pkg/mod/github.com/hashicorp /lib/

# Looking for all possible License/Notice files and copying them to the image
RUN find $GOPATH/pkg/mod -regextype posix-extended -iregex '.*(license|notice)(\.md|\.txt|$)' \
         -exec \
            sh -c 'mkdir -pv /licenses/$(echo "$0" | sed -E "s/\/(license|notice).*$//gi") \
                   && cp -v "$0" /licenses/$(echo "$0" | sed -E "s/\/(license|notice).*$//gi")' {} \;

FROM registry.access.redhat.com/${BASE_IMAGE}/ubi-minimal AS ubi
RUN microdnf update -y && microdnf clean all

LABEL name="Percona Server for MongoDB Operator" \
      vendor="Percona" \
      summary="Percona Server for MongoDB Operator simplifies the deployment and management of Percona Server for MongoDB in a Kubernetes or OpenShift environment" \
      description="Percona Server for MongoDB is our free and open-source drop-in replacement for MongoDB Community Edition. It offers all the features and benefits of MongoDB Community Edition, plus additional enterprise-grade functionality." \
      maintainer="Percona Development <info@percona.com>"

COPY --from=go_builder /usr/local/bin/percona-server-mongodb-operator /usr/local/bin/percona-server-mongodb-operator
COPY --from=go_builder /licenses/* /licenses
COPY LICENSE /licenses/
COPY --from=go_builder /usr/local/bin/mongodb-healthcheck /mongodb-healthcheck
# Mozilla licensed source code should be included
COPY  --from=go_builder /lib/hashicorp /lib
COPY build/init-entrypoint.sh /init-entrypoint.sh
COPY build/ps-entry.sh /ps-entry.sh
COPY build/physical-restore-ps-entry.sh /physical-restore-ps-entry.sh
COPY build/pbm-entry.sh /pbm-entry.sh
COPY build/logcollector /logcollector
COPY build/mongot-entrypoint.sh /mongot-entrypoint.sh

USER 2
