//go:build !darwin

package codec

import "errors"

func newDarwinVideoToolboxEncoder(_ Options) (SegmentEncoder, error) {
	return nil, errors.New("videotoolbox helper only available on darwin")
}
