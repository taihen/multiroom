//go:build !linux

package stream

// soRxqOvfl mirrors linux's SO_RXQ_OVFL (40). It is defined here so the
// cross-platform pump and its tests build on non-linux dev machines, where
// real overflow control messages never arrive.
const soRxqOvfl = 0x28
