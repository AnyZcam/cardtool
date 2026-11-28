# cardtool

Gets a memory card ready for a Nikon Z camera to start from: it checks the card,
converts it to MBR if needed (your files stay), and copies ZFlashCore onto it.
The [ZFlashKit](https://github.com/AnyZcam/ZFlashKit) app does all of this for
you; cardtool is the same thing as a command, for macOS, Windows and Linux.

## Get it

Install [Go](https://go.dev/dl/), then:

```sh
go build ./cmd/cardtool
```

## Use it

```sh
cardtool list                 # the memory cards in your computer
cardtool inspect              # can the camera use this card?
cardtool add-mbr              # convert the card to MBR, keeping its files
cardtool boot SAPP-ZR-0.2.0.bin   # put ZFlashCore on the card
cardtool unmount              # safe to remove
```

With more than one card in the computer, add the card's name from `cardtool list`.

## License

Free to use and share, not for commercial use ([CC BY-NC-SA 4.0](LICENSE)).
