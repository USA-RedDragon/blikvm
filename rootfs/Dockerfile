FROM alpine:3.25.0@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc

ARG ADMIN_USER=admin

RUN apk add --no-cache \
    openrc \
    busybox-openrc \
    openssh-server \
    openssh-server-common-openrc \
    openssh-keygen \
    sudo \
    ifupdown-ng \
    e2fsprogs \
    sfdisk \
    partx \
    wpa_supplicant \
    iw \
    linux-pam \
    && apk del --no-cache apk-tools \
    && rm -rf /var/cache/apk /etc/apk/cache

COPY overlay/ /

RUN adduser -S -D -H -h /dev/null -s /sbin/nologin klogd \
    && addgroup -S blikvmd \
    && adduser -S -D -H -h /dev/null -s /sbin/nologin -G blikvmd blikvmd \
    && adduser -D -u 1000 -h /home/${ADMIN_USER} -s /bin/sh -G wheel ${ADMIN_USER} \
    && sed -i -e "s/^${ADMIN_USER}:[^:]*:/${ADMIN_USER}:*:/" -e 's/^root:[^:]*:/root:!:/' /etc/shadow \
    && sed -i "s/@ADMIN_USER@/${ADMIN_USER}/g" /etc/ssh/sshd_config /etc/sudoers.d/admin \
    && echo "${ADMIN_USER}" > /etc/blikvm/admin-user \
    && chmod 0440 /etc/sudoers.d/admin \
    && visudo -c -q \
    && rm -f /etc/init.d/acpid /etc/init.d/hwdrivers /etc/init.d/machine-id /etc/init.d/watchdog /etc/conf.d/acpid /etc/conf.d/watchdog \
    && for s in binfmt bootmisc cgroups consolefont crond firstboot hwclock loadkmap local loopback modloop modules mtab \
                netmount net-online numlock osclock procfs rdate runsvdir s6-svscan savecache save-keymaps \
                save-termencoding seedrng staticroute swap swclock sysfsconf termencoding user wpa_cli wpa_supplicant; do \
           rm -f /etc/init.d/$s; \
       done \
    && rm -f /etc/network/if-up.d/dad \
    && rm -rf /etc/ssh/sshd_config.d /etc/motd.d /etc/periodic /etc/crontabs /var/spool/cron \
    && mkdir -p /data /var/lib/misc \
    && ln -s /data/blikvmd /var/lib/blikvmd \
    && for c in reboot poweroff halt; do ln -sf /usr/libexec/blikvm/shutdown-request /sbin/$c; done \
    && rm -rf /var/tmp && ln -s /tmp /var/tmp \
    && for s in sysfs devfs dmesg blikvm-link; do rc-update add $s sysinit; done \
    && for s in blikvm-clock hostname sysctl localmount syslog klogd networking blikvm-data blikvm-system blikvm-hostkeys; do rc-update add $s boot; done \
    && for s in sshd ntpd blikvm-reboot blikvm-helper blikvmd-prepare blikvmd blikvmd-gadget blikvm-wifi blikvm-boot-ok; do rc-update add $s default; done \
    && for s in killprocs mount-ro; do rc-update add $s shutdown; done \
    && test -x /usr/sbin/unix_chkpwd && test -x /usr/sbin/iw && test -x /usr/bin/cryptpw \
    && mv /etc/shadow /etc/shadow.image \
    && rm -f /etc/shadow- \
    && ln -s /data/system/shadow /etc/shadow
COPY --from=blikvmd . /
