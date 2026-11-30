# League Mission Read

League Mission Read is a Windows utility that marks new missions as viewed across the League of Legends Objectives tabs. With the client signed in, run `LeagueMissionRead.exe`. The tool reports the result after checking the mission count again.

For a read-only count, run `LeagueMissionRead.exe --check`.

## Build on Windows x64

Build from the project root with Go 1.27.4 or newer.

```powershell
go build -trimpath -buildvcs=false -ldflags '-s -w -H=windowsgui' -o LeagueMissionRead.exe .
```

The source includes the Windows icon resource.

## Privacy

All requests go to the running League client on `127.0.0.1`. The client session token stays in memory for the duration of the run. The tool keeps no account records, settings, or logs on disk.

This is a community utility that uses Riot's local League Client API. Client updates can change that interface. [Riot's League Client API documentation](https://developer.riotgames.com/docs/lol#league-client-api)
