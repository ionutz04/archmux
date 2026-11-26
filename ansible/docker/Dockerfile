# Ansible control node in a container (the host gets nothing installed).
# Build: docker build -t archmox-ansible ansible/docker
FROM python:3.13-slim
RUN apt-get update && apt-get install -y --no-install-recommends openssh-client sshpass \
    && rm -rf /var/lib/apt/lists/* \
    && pip install --no-cache-dir "ansible-core>=2.18,<2.20" \
    && ansible-galaxy collection install community.general
ENV ANSIBLE_COLLECTIONS_PATH=/work/ansible/collections:/root/.ansible/collections \
    ANSIBLE_HOST_KEY_CHECKING=False
WORKDIR /work/ansible
ENTRYPOINT ["ansible-playbook"]
