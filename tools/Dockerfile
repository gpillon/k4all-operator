# The image of the operator's helper pods (--tools-image): the probe of an NFS
# class, the programs that a component puts on the nodes, the manifests of the
# static pods. They need a shell, GNU coreutils (the probe reads an SELinux
# context with stat), grep, curl, tar and gzip. A script that needs more needs
# a new tag of this image first: see .github/workflows/build-tool-container.yml.
FROM registry.fedoraproject.org/fedora-minimal:44@sha256:c5f5dd48ff2fe0c7f40498aae902c952a45567d17e7ab56c1e6bab273bff69cb

LABEL org.opencontainers.image.source="https://github.com/gpillon/k4all-operator"
LABEL org.opencontainers.image.description="The helper pods of the k4all-operator"

# By path: the base has a small variant of some of them, which is enough.
RUN dnf5 install -y --setopt=install_weak_deps=False \
        /usr/bin/curl /usr/bin/tar /usr/bin/gzip /usr/bin/grep && \
    dnf5 clean all && \
    for tool in curl tar gzip grep cat chmod chown cp cut mkdir mktemp mv rm stat touch; do \
        command -v "$tool" || exit 1; \
    done && \
    stat --version | grep 'GNU coreutils'

CMD ["/bin/sh"]
