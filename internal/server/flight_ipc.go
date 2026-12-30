package server

import (
	"github.com/apache/arrow-go/v18/arrow/ipc"
	flatbuffers "github.com/google/flatbuffers/go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var errParameterIPC = status.Error(codes.InvalidArgument, "invalid Arrow parameter metadata")

// The IPC decoder allocates from FlatBuffer vector counts and walks schema
// children before it exposes any arrays. Check these counts and the supported
// schema shape before handing it the message. Slot numbers follow Arrow's
// Message.fbs and Schema.fbs.
func validateParameterIPC(data []byte, bodyBytes int, budget *int64) (err error) {
	defer func() {
		if recover() != nil { // FlatBuffers' Go table accessors are unchecked.
			err = errParameterIPC
		}
	}()
	msg := flatbuffers.Table{Bytes: data, Pos: flatbuffers.GetUOffsetT(data)}
	if size := msg.GetInt64Slot(10, 0); size < 0 || size > int64(bodyBytes) {
		return errParameterIPC
	}
	header := ipcTable(&msg, 8)
	if !chargeIPCMetadata(&msg, 12, budget) { // Message.custom_metadata
		return errFlightParameterBytes
	}
	kind := ipc.MessageType(msg.GetByteSlot(6, 0))
	switch kind {
	case ipc.MessageSchema:
		if !chargeIPCMetadata(&header, 8, budget) { // Schema.custom_metadata
			return errFlightParameterBytes
		}
		fields := len(ipcVector(&header, 6, 4)) / 4
		if !chargeIPC(budget, int64(fields)*128) { // decoded fields and type descriptors
			return errFlightParameterBytes
		}
		for i := range fields {
			field := ipcVectorTable(&header, 6, i)
			if len(ipcVector(&field, 14, 4)) != 0 {
				return status.Error(codes.InvalidArgument, "nested Arrow parameter types are unsupported")
			}
			if !chargeIPC(budget, int64(len(ipcVector(&field, 4, 1)))) ||
				!chargeIPCMetadata(&field, 16, budget) { // Field.custom_metadata
				return errFlightParameterBytes
			}
			switch field.GetByteSlot(8, 0) {
			case 10: // Schema.fbs Type.Timestamp
				typ := ipcTable(&field, 10)
				if !chargeIPC(budget, int64(len(ipcVector(&typ, 6, 1)))) { // Timestamp.timezone
					return errFlightParameterBytes
				}
			case 14: // Schema.fbs Type.Union
				return status.Error(codes.InvalidArgument, "union Arrow parameter types are unsupported")
			}
		}
		return nil
	case ipc.MessageDictionaryBatch:
		header = ipcTable(&header, 6) // DictionaryBatch.data
	case ipc.MessageRecordBatch:
	default:
		return errParameterIPC
	}
	ipcVector(&header, 6, 16) // RecordBatch.nodes
	buffers := ipcVector(&header, 8, 16)
	bufferCount := int64(len(buffers) / 16)
	if !chargeIPC(budget, bufferCount*64) { // decoded buffer descriptors
		return errFlightParameterBytes
	}
	for len(buffers) != 0 {
		offset, size := flatbuffers.GetInt64(buffers), flatbuffers.GetInt64(buffers[8:])
		if offset < 0 || offset > int64(bodyBytes) || size < 0 || size > int64(bodyBytes)-offset {
			return errParameterIPC
		}
		if !chargeIPC(budget, size) {
			return errFlightParameterBytes
		}
		buffers = buffers[16:]
	}
	counts := ipcVector(&header, 12, 8)
	for len(counts) != 0 {
		count := flatbuffers.GetInt64(counts)
		if count < 0 || count > bufferCount {
			return errParameterIPC
		}
		bufferCount -= count
		counts = counts[8:]
	}
	return nil
}

func chargeIPC(budget *int64, size int64) bool {
	if size > *budget {
		return false
	}
	*budget -= size
	return true
}

// FlatBuffers can refer to the same string or table multiple times. Charge
// each decoded copy independently of the physical message size.
func chargeIPCMetadata(parent *flatbuffers.Table, slot flatbuffers.VOffsetT, budget *int64) bool {
	count := len(ipcVector(parent, slot, 4)) / 4
	if !chargeIPC(budget, int64(count)*64) {
		return false
	}
	for i := range count {
		entry := ipcVectorTable(parent, slot, i)
		size := int64(len(ipcVector(&entry, 4, 1))) + int64(len(ipcVector(&entry, 6, 1)))
		if !chargeIPC(budget, size) {
			return false
		}
	}
	return true
}

func ipcVectorTable(parent *flatbuffers.Table, slot flatbuffers.VOffsetT, index int) flatbuffers.Table {
	start := parent.Vector(flatbuffers.UOffsetT(parent.Offset(slot)))
	return flatbuffers.Table{Bytes: parent.Bytes, Pos: parent.Indirect(start + flatbuffers.UOffsetT(index)*4)}
}

func ipcTable(parent *flatbuffers.Table, slot flatbuffers.VOffsetT) flatbuffers.Table {
	offset := parent.Offset(slot)
	if offset == 0 {
		panic(errParameterIPC)
	}
	return flatbuffers.Table{Bytes: parent.Bytes, Pos: parent.Indirect(parent.Pos + flatbuffers.UOffsetT(offset))}
}

func ipcVector(parent *flatbuffers.Table, slot flatbuffers.VOffsetT, width int) []byte {
	offset := flatbuffers.UOffsetT(parent.Offset(slot))
	if offset == 0 {
		return nil
	}
	start := int(parent.Vector(offset))
	count := parent.VectorLen(offset)
	if start < 0 || start > len(parent.Bytes) || count < 0 || count > (len(parent.Bytes)-start)/width {
		panic(errParameterIPC)
	}
	return parent.Bytes[start : start+width*count]
}
