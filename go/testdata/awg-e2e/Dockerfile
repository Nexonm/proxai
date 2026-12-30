FROM debian:trixie-slim
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends openssh-server curl ca-certificates iproute2 sudo python3 iptables && rm -rf /var/lib/apt/lists/*
RUN mkdir -p /run/sshd && echo 'root:clp-test-password' | chpasswd && printf '\nPermitRootLogin yes\nPasswordAuthentication yes\n' >> /etc/ssh/sshd_config
COPY redirect.py /usr/local/lib/clp-test-redirect.py
CMD ["/usr/lib/systemd/systemd"]
