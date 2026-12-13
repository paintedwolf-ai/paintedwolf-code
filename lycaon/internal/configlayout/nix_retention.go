package configlayout

func (retention *NixRetention) Close() {
	if retention != nil && retention.release != nil {
		retention.release()
	}
}
