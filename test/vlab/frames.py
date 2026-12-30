# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# Test frames for the bridge of a SONiC-VS switch, run there as root:
#
#   frames.py send PORT SOURCE DESTINATION   40 frames in 8 seconds, as if they
#                                            came in from the wire on PORT
#   frames.py listen SECONDS                 prints "INTERFACE SOURCE COUNT" for
#                                            every interface they pass
#
# A front-panel port of SONiC-VS is a multi-queue tap device that syncd holds.
# Frames written to another queue of it are received by the port, also when the
# lab connects nothing to it. The frames are unicast with an ethertype for local
# experiments, so no trap for ARP, LLDP or broadcast touches them.

import collections, fcntl, os, select, socket, struct, sys, time

ETHERTYPE = 0x88B5  # local experimental


def send(port, src, dst):
    if not os.path.exists("/sys/class/net/%s/tun_flags" % port):
        sys.exit("%s is not a tap device" % port)
    mac = lambda s: bytes.fromhex(s.replace(":", ""))
    fd = os.open("/dev/net/tun", os.O_RDWR)
    # TUNSETIFF with IFF_TAP | IFF_MULTI_QUEUE | IFF_NO_PI
    fcntl.ioctl(fd, 0x400454CA, struct.pack("16sH22x", port.encode(), 0x0002 | 0x0100 | 0x1000))
    for _ in range(40):
        os.write(fd, mac(dst) + mac(src) + struct.pack("!H", ETHERTYPE) + b"vlab-054".ljust(50, b"\0"))
        time.sleep(0.2)


def listen(seconds):
    s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW, socket.htons(3))
    seen, end = collections.Counter(), time.monotonic() + float(seconds)
    while time.monotonic() < end:
        if select.select([s], [], [], 0.5)[0]:
            frame, addr = s.recvfrom(2048)
            if frame[12:14] == struct.pack("!H", ETHERTYPE):
                seen[addr[0], frame[6:12].hex(":")] += 1
    for (dev, src), n in sorted(seen.items()):
        print(dev, src, n)


{"send": send, "listen": listen}[sys.argv[1]](*sys.argv[2:])
