# pile/format

This package turns chunks into the bytes of a pile file and back. It does not open
files. Most programs need only the [pile](../readme.md) package.

- [format.md](format.md) describes the file format completely.
- [testdata](testdata/readme.md) has example files to test another reader with.

You meet this package when you work on the stored chunks of a world, where nothing
is lost even if the program does not know a block:

```go
d := p.In(world.Overworld)
reg := p.Registry()
gold, err := reg.State("minecraft:gold_block", nil, 0)
if err != nil {
	return err
}
for c, err := range d.Chunks() {
	if err != nil {
		return err
	}
	e, err := format.Edit(c, false, reg)
	if err != nil {
		return err
	}
	e.SetBlock(0, 100, 0, 0, gold)
	if c, err = e.Chunk(); err != nil {
		return err
	}
	if err := d.StoreChunk(c); err != nil {
		return err
	}
}
err = p.Save()
```

A `Chunk` never changes and may be used from many goroutines. An `Editor` makes a
new one. A block is a `State`: its name and properties as Minecraft writes them. A
state that the server does not have is kept as it is, and `Known` tells.
