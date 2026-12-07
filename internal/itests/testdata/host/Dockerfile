# Fixture "host" image (ADR-0008 integration harness): an alpine machine that
# ctmgr SSHes into, standing in for a remote container host.
#
#   - openssh-server: the SSH layer ctmgr dials
#   - docker-cli + docker-cli-compose: the engine client — the container's
#     docker CLI operates the dind service's daemon (DOCKER_HOST below), so
#     `docker compose` runs here against the remote engine
#   - tar: what backup needs (busybox tar would also satisfy `command -v tar`)
FROM alpine:3.20

RUN apk add --no-cache openssh-server docker-cli docker-cli-compose tar \
	&& mkdir -p /var/run/sshd

# The engine lives in the dind service, not here. ENV covers `docker exec`
# paths (compose exec injects the service env); SSH sessions get nothing from
# the image env, so the startup command below also installs a docker context
# pointing at dind — the CLI picks that up with no environment required.
ENV DOCKER_HOST=tcp://dind:2375

# The per-run keys dir is mounted read-only at /keys; authorized_keys is
# copied into root's .ssh before sshd starts. Host keys are generated at
# startup (thrown away with the container).
CMD ["sh", "-ec", "mkdir -p /root/.ssh && cp /keys/authorized_keys /root/.ssh/authorized_keys && chmod 700 /root/.ssh && chmod 600 /root/.ssh/authorized_keys && ssh-keygen -A && mkdir -p /root/.docker && docker context create dind --docker host=tcp://dind:2375 >/dev/null && docker context use dind >/dev/null && exec /usr/sbin/sshd -D -e"]
