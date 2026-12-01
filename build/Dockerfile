FROM quay.io/redhat-services-prod/openshift/boilerplate:latest@sha256:78110c2274df4d84b855849fd4a677606963bf630a3b06bef56a744c0ed41a33 AS builder
ENV OPERATOR_PATH=/gcp-project-operator
COPY . ${OPERATOR_PATH}
WORKDIR ${OPERATOR_PATH}

# Build
RUN make go-build

FROM registry.access.redhat.com/ubi9/ubi-minimal:9.9-1796101129@sha256:5b61e076a4f213441175e0b7b48f4c0ddd574760d78fddb098c426e0417d1fe3
ENV OPERATOR_PATH=/gcp-project-operator \
    OPERATOR_BIN=gcp-project-operator

WORKDIR /root/
COPY --from=builder /gcp-project-operator/build/_output/bin/${OPERATOR_BIN} /usr/local/bin/${OPERATOR_BIN}
LABEL io.openshift.managed.name="gcp-project-operator" \
    io.openshift.managed.description="This operator will be responsible for managing GCP project and credentials."
ENTRYPOINT ["/usr/local/bin/gcp-project-operator"]
