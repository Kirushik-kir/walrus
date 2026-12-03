#syntax=docker/dockerfile:1.7
#=============================================================================
#Walrus - образ узла лаборатории.
#
#Один образ содержит все компоненты стенда (etcd + PostgreSQL 16 + Patroni +
#HAProxy). Роль конкретного контейнера определяется первым аргументом
#ENTRYPOINT: etcd | patroni | haproxy.
#
#Провижининг выполняется НА ЭТАПЕ СБОРКИ (Ansible, connection=local), а не при
#старте контейнера: контейнер должен подниматься за секунды и без сети.
#Всё, что зависит от конкретного узла (имя, адреса), подставляется entrypoint-
#скриптом из переменных окружения - см. provisioning/docker/*.sh.
#=============================================================================
ARG DEBIAN_RELEASE=bookworm
FROM debian:${DEBIAN_RELEASE}-slim

#ETCDCTL_API=3 обязателен: в etcd 3.4 (пакет Debian bookworm) etcdctl по
#умолчанию работает с v2 API, дефолт сменился только в 3.5. Без этого
#provisioning/docker/healthcheck.sh (etcdctl endpoint health) падает с
#"not supported in v2", dcs-контейнеры никогда не становятся healthy,
#и patroni не стартует по depends_on: service_healthy.
ENV DEBIAN_FRONTEND=noninteractive \
    LANG=C.UTF-8 \
    LC_ALL=C.UTF-8 \
    PIP_NO_CACHE_DIR=1 \
    PYTHONUNBUFFERED=1 \
    ANSIBLE_CONFIG=/opt/walrus/ansible/ansible.cfg \
    ETCDCTL_API=3

#--- 1. Минимальный рантайм для Ansible --------------------------------------
#python3-apt нужен модулю apt (интерпретатор /usr/bin/python3, см. inventory).
RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        ca-certificates \
        curl \
        gnupg \
        python3 \
        python3-apt \
        python3-pip \
        python3-venv \
        gettext-base \
        gosu \
        sudo \
        tini \
    && rm -rf /var/lib/apt/lists/*

#--- 2. В контейнере нет systemd --------------------------------------------
#postinst-скрипты пакетов (postgresql-common, etcd-server, haproxy) пытаются
#запускать сервисы. Возвращаем 101 = "не запускать" - стандартный контракт
#invoke-rc.d/policy-rc.d.
RUN printf '#!/bin/sh\nexit 101\n' > /usr/sbin/policy-rc.d \
    && chmod 0755 /usr/sbin/policy-rc.d

#--- 3. Ansible в изолированном venv (PEP 668: system pip заблокирован) ------
RUN python3 -m venv /opt/ansible/venv \
    && /opt/ansible/venv/bin/pip install --no-cache-dir --upgrade pip \
    && /opt/ansible/venv/bin/pip install --no-cache-dir "ansible-core==2.16.6"

#Patroni ставится Ansible-ролью в /opt/patroni (не в /opt/patroni/venv):
#туда же pip кладёт patroni/patronictl и остальные консольные скрипты.
#Этот PATH нужен и в неинтерактивных exec-сессиях, поэтому задаётся ENV,
#а не в .bashrc/.profile. etcdctl ставится пакетом Debian в /usr/bin.
#patronictl без -c ищет ~/.config/patroni/patronictl.yaml (путь зависит от
#пользователя) и не знает scope/DCS. Указываем на реальный patroni.yml,
#который entrypoint рендерит при старте: тогда `patronictl list` работает
#сразу, без явного -c.
ENV PATH=/opt/ansible/venv/bin:/opt/patroni/bin:${PATH} \
    PATRONICTL_CONFIG_FILE=/etc/patroni/patroni.yml

#--- 4. Провижининг образа ---------------------------------------------------
#cwd = каталог ansible: относительные пути roles_path/inventory в ansible.cfg
#резолвятся от рабочего каталога, так что запускать нужно именно отсюда.
COPY ansible /opt/walrus/ansible
WORKDIR /opt/walrus/ansible
RUN ansible-playbook \
        -i inventory/hosts.yml \
        playbooks/site.yml \
        -e walrus_become=false \
        -e walrus_manage_services=false \
        -e walrus_configure_host=false

#--- 5. Рантайм --------------------------------------------------------------
COPY docker /opt/walrus/docker
RUN chmod 0755 /opt/walrus/docker/*.sh \
    && install -d -o postgres -g postgres -m 0755 /var/lib/postgresql \
    && rm -rf /var/lib/apt/lists/* /var/cache/apt/archives/*.deb /tmp/* /root/.cache

WORKDIR /var/lib/postgresql

EXPOSE 2379 2380 5432 8008 5000 5001 7000

STOPSIGNAL SIGTERM
ENTRYPOINT ["/opt/walrus/docker/entrypoint.sh"]
CMD ["help"]
