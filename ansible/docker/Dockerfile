# SPDX-License-Identifier: AGPL-3.0-or-later
# Ansible control node in a container: the workstation gets nothing installed.
# Build:  docker build -t archmox-ansible ansible/docker      (run.sh does it on first use)
FROM python:3.13-slim

ARG ANSIBLE_CORE_VERSION=2.20.11

RUN apt-get update \
    && apt-get install -y --no-install-recommends openssh-client sshpass git \
    && rm -rf /var/lib/apt/lists/*

COPY requirements.txt requirements.yml /tmp/
RUN pip install --no-cache-dir "ansible-core==${ANSIBLE_CORE_VERSION}" -r /tmp/requirements.txt \
    && ansible-galaxy collection install -r /tmp/requirements.yml -p /usr/share/ansible/collections

# The repo is mounted at /work; our own collection lives in ansible/collections.
ENV ANSIBLE_COLLECTIONS_PATH=/work/ansible/collections:/usr/share/ansible/collections \
    ANSIBLE_CONFIG=/work/ansible/ansible.cfg \
    ANSIBLE_FORCE_COLOR=1 \
    PYTHONDONTWRITEBYTECODE=1
WORKDIR /work/ansible
ENTRYPOINT ["ansible-playbook"]
