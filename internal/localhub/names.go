package localhub

import (
	"math/rand/v2"
	"strings"
)

var (
	nameFirst = strings.Fields(`amber ancient astral azure brave bright bronze calm clever cobalt copper cosmic
		crimson crystal curious daring distant eager early electric emerald faint fearless frosty gentle gilded
		golden hidden hollow humble icy indigo ivory jade keen lively lone lucid lunar mellow misty noble opal
		pale patient placid polar proud quick quiet rapid restless rustic scarlet silent silver sleepy solar
		stellar still subtle swift tidal vivid`)
	nameSecond = strings.Fields(`anchor aurora badger beacon bramble canyon cedar cipher comet condor coral
		crater dynamo ember falcon fern fjord forge galleon garnet geyser glacier golem harbor heron horizon
		island juniper kestrel lagoon lantern lynx mammoth maple meadow meteor mirror monsoon nebula oracle
		orchid osprey otter pebble phoenix pine prairie quarry quartz raven reef sparrow sphinx spire summit
		thicket thunder tundra valley voyager walrus willow zephyr`)
)

// newName returns a name such as astral-golem-k3x9. Names are only for display,
// so nothing breaks if two sessions get the same one.
func newName() string {
	const letters = "abcdefghijklmnopqrstuvwxyz0123456789"
	var end [4]byte
	for i := range end {
		end[i] = letters[rand.IntN(len(letters))]
	}
	return nameFirst[rand.IntN(len(nameFirst))] + "-" + nameSecond[rand.IntN(len(nameSecond))] + "-" + string(end[:])
}
