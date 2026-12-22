//go:build !linux

package stream

// soRxqOvfl mirrors linux's SO_RXQ_OVFL (40). It is defined here so the
// cross-platform pump and its tests build on non-linux dev machines, where
// real overflow control messages never arrive.
const soRxqOvfl = 0x28

// scmTimestampNS mirrors linux's SCM_TIMESTAMPNS (35). Defined here so the
// cross-platform pump and its timestamp test build on non-linux dev machines.
const scmTimestampNS = 0x23
