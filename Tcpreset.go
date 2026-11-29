package main

// Active termination of banned connections.
//
// Dropping a banned client's packets stops its stream, but the SpyServer side
// keeps the TCP connection (and its only client slot) until its own
// retransmission timeout, which can take tens of minutes. ssmon sees every
// client->server packet, so it knows the exact sequence number the server
// expects next and can send the server a TCP RST on the client's behalf (the
// same trick as tcpkill). The server drops the connection at once.

import (
	"encoding/binary"
	"fmt"
	"syscall"
)

// sendTCPReset sends one RST segment src:sport -> dst:dport with the given
// sequence number through a raw socket (needs CAP_NET_RAW). The kernel fills
// in the IP checksum, ID and total length.
func sendTCPReset(src, dst [4]byte, sport, dport uint16, seq uint32) error {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_RAW, syscall.IPPROTO_RAW)
	if err != nil {
		return fmt.Errorf("raw socket: %w", err)
	}
	defer syscall.Close(fd)

	pkt := make([]byte, 40)
	// IPv4 header
	pkt[0] = 0x45 // version 4, IHL 5
	binary.BigEndian.PutUint16(pkt[2:4], 40)
	binary.BigEndian.PutUint16(pkt[6:8], 0x4000) // don't fragment
	pkt[8] = 64                                  // TTL
	pkt[9] = syscall.IPPROTO_TCP
	copy(pkt[12:16], src[:])
	copy(pkt[16:20], dst[:])
	// TCP header
	t := pkt[20:]
	binary.BigEndian.PutUint16(t[0:2], sport)
	binary.BigEndian.PutUint16(t[2:4], dport)
	binary.BigEndian.PutUint32(t[4:8], seq)
	t[12] = 5 << 4 // data offset: 20 bytes
	t[13] = tcpRST
	binary.BigEndian.PutUint16(t[16:18], tcpChecksum(src, dst, t))

	return syscall.Sendto(fd, pkt, 0, &syscall.SockaddrInet4{Addr: dst})
}

// tcpChecksum computes the TCP checksum including the IPv4 pseudo header.
func tcpChecksum(src, dst [4]byte, seg []byte) uint16 {
	var sum uint32
	add := func(b []byte) {
		for i := 0; i+1 < len(b); i += 2 {
			sum += uint32(b[i])<<8 | uint32(b[i+1])
		}
		if len(b)%2 == 1 {
			sum += uint32(b[len(b)-1]) << 8
		}
	}
	add(src[:])
	add(dst[:])
	sum += syscall.IPPROTO_TCP + uint32(len(seg))
	add(seg)
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	return ^uint16(sum)
}
