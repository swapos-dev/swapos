// Package firstboot implements `swapos init`, the first-boot wizard of the
// Alpine image, and `swapos init apply`, which the image runs at every boot
// (ADR-0017).
//
// /etc, /root and /home are volatile (ADR-0016). The wizard therefore never
// saves a copy of them: it stores a few explicit settings on the data volume, and
// apply recreates the admin account from those settings on the fresh /etc.
//
// Only Linux is supported; on other systems Main reports that and fails.
package firstboot
