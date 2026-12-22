package channel

import (
	"context"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

type countingConfigSource struct {
	calls int
}

func (s *countingConfigSource) Name() string {
	return "counting"
}

func (s *countingConfigSource) Update(context.Context, *logrus.Entry) error {
	return nil
}

func (s *countingConfigSource) Version(string, map[string]string) (ConfigVersion, error) {
	s.calls++
	return nil, nil
}

func TestCachingSourceVersionSortsOverrideKeys(t *testing.T) {
	src := &countingConfigSource{}
	cs := NewCachingSource(src)
	overrides := map[string]string{
		"a": "1",
		"b": "2",
		"c": "3",
		"d": "4",
		"e": "5",
	}

	for i := 0; i < 50; i++ {
		_, err := cs.Version("main", overrides)
		require.NoError(t, err)
	}
	require.Equal(t, 1, src.calls)

	overrides["e"] = "6"
	_, err := cs.Version("main", overrides)
	require.NoError(t, err)
	require.Equal(t, 2, src.calls)

	require.NoError(t, cs.Update(context.Background(), logrus.NewEntry(logrus.New())))
	_, err = cs.Version("main", overrides)
	require.NoError(t, err)
	require.Equal(t, 3, src.calls)
}
