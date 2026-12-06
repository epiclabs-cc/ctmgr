# APP - ctmgr

## Overview

Container manager, or `ctmgr`, is a simple container management tool that can keep track of container stacks running on a remote container host running Docker (or Podman, after v1). 

The main and initial functions of ctmgr will be:

1. Run backups of container stacks.
2. Know what image version, or versions, of containers a stack is currently running.
3. Upgrade container versions, pull the new version, and restart the container stack.

## Features & Requirements 

In order to be able to track data and run backups of the stacks, ctmgr will need to be able to interact with the container host. Initially, this will be handled using SSH, requiring that the ctmgr host's public key has been installed on the remote container host. No agent should be required on the container host in v1.

In Phase 1 the app will start as a single binary (and may stay that way forever) and provide a CLI to operate. In Phase 2, it will be expanded with an API and a web UI to see and interact with the container hosts and view basic container management info, including container versions running, backups taken, backup schedules, etc.

In order to create an as simple proof of concept as possible, we will need to use and maintain a few concepts and conventions to make it easy to run. For example:

* Container stacks on hosts run under a given/configurable user and in a named directory, like 'containers'. For instance, if we're running an Nginx container, it could be running under `/home/ctmgr/containers/nginx` and accepting both `compose.yml` and `docker-compose.yml`. The default will just be `compose.yml` as that is the OCI standard. 
* Every stack will have a `.env` in its root. 
* The `.env` file will include standardized vars, like the image tag (`IMG_TAG`) for the container version and maybe later additional key/value pairs. The value of `IMG_TAG` will hold the container image version running. This will serve to promote the use of specific image tags and versions rather than just relying on "latest", which may cause issues.
* Backups will simply run a `tar` command to take a backup of a target container/directory. 
* It is also assumed (for v1, at least) that all containers use simple bind mounts inside of its own stack directory.
* The resulting tarball including the backup will be named something along the lines of `containerhost-hostname_container-stack-name_YYYYMMDD-HHmm.tar.gz`.
* There will be a local backup directory in the container host.
* Backups can be pulled (over SCP) from the container host to the ctmgr host.
* Backups created on the container host, as well as the ctmgr host will have a retention policy, after which it will be deleted in either or on both hosts.
* The app will need an auth system. To start, the first user (admin) could be set up using a CLI command.

## Tech Stack

It is envisioned that the tech stack should be relatively simple and provide an easy upgrade option. To start, some ideas would be to use:

* Golang (single binary, cross-platform)
* SQLite (simple db)
* SSH (secure connectivity)

## Packaging

Since we will use a single binary format of the app, it is probably simplest to run it at a systemd unit to start. After the proof of concept has been validated, also providing a docker compose deployment would likely be an option we want to pursue.

