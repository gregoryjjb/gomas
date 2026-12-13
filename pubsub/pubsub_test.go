package pubsub_test

import (
	"gregoryjjb/gomas/pubsub"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
)

func TestPubsub(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ps := pubsub.New[string]()

		id1, ch1 := ps.Subscribe()
		defer ps.Unsubscribe(id1)
		id2, ch2 := ps.Subscribe()
		var val1, val2 string

		go func() {
			for v := range ch1 {
				val1 = v
			}
		}()
		go func() {
			for v := range ch2 {
				val2 = v
			}
		}()

		synctest.Wait()

		ps.Publish("a")
		synctest.Wait()

		assert.Equal(t, "a", val1)
		assert.Equal(t, "a", val2)

		ps.Unsubscribe(id2)

		ps.Publish("b")
		synctest.Wait()

		assert.Equal(t, "b", val1)
		assert.Equal(t, "a", val2)
	})
}
