# Branches

Linuxで実行中のプロセスと作業ファイルを保存し、同じ時点から複数の試行を始めるための単一ホスト向けCLIです。分岐を作るときはチェックポイントへの参照だけを記録します。コマンドを渡した分岐だけがVMを使い、成功したターンの最後に再び状態を保存してVMを終了します。

たとえば、テストランナーが依存関係を読み込んだところで親の状態を保存し、修正案を100通り登録できます。そのうち2案だけを試す場合、残り98案のためにVMを起動したりメモリを予約したりする必要はありません。

## テストした状態を親に採用する

同じ初期状態から複数の案を試し、選んだ案のファイルと実行中のプロセスを親に引き継げます。成功したターンは `--metrics` で、そのターンが確定した時点の識別子（receipt）を返します。`adopt` は候補の識別子が一致し、かつ親が分岐時点の状態を保っている場合に、親の参照先を1トランザクションで更新します。採用の際に新しいVMやイメージを作る必要はありません。

```sh
./branches fork main fix-a fix-b
./branches turn --metrics fix-a 'echo 42 > answer; test "$(cat answer)" = 42' 2> review.json
review=$(jq -er .receipt review.json)
./branches adopt main fix-a --at "$review"
./branches turn main 'cat answer'
```

`review.json` は成功した検査が返したものを使います。後から `head` で読み直すと、その間に別の処理が書いた世代を選ぶことがあります。旧版のストアは自動移行します。初期のスキーマで親子関係が記録されていない枝は、移行後に改めて分岐してください。既に親子関係を記録しているストアはそのまま使えます。

## 複数の修正案を並行して試す

起動済みのテストサーバーを共有の出発点にできます。まず親を1回だけ分岐し、修正コマンドと共通のテストを `race` に渡します。

```sh
./branches fork main proposed
./branches race --parallel 2 --test 'grep -qx 42 answer' proposed \
  'echo 41 > answer' 'echo 42 > answer' > winner.json
./branches adopt main proposed --at "$(jq -er .receipt winner.json)"
```

各候補は同じ世代を復元した専用のVMで動きます。修正とテストの両方に最初に合格した候補を保存し、残りのVMを終了します。返り値のJSONには候補番号（1始まり）、ブランチ名、保存した世代の識別子が入ります。全案が不合格なら保存しません。実行中に別の呼び出しが対象の枝を更新した場合は、その更新を保ちます。

既定の並列数は2で、ストアの実行枠数が上限です。入力順に選びたいときは `--parallel 1` を指定します。開始時点を固定するには `--at RECEIPT`、別の呼び出しが実行枠を使っている間も待つには `--wait 5s` を使います。Goからは `Client.Race` の返り値に含まれる `Review` をそのまま `Adopt` または `Export` に渡せます。

## Goアプリから修正候補を選ぶ

ストアを初期化したら、次のサンプルで2つの修正案を試せます。1案目はテストに失敗し、2案目のファイルと実行中プロセスが親に引き継がれます。 `-export accepted.tar.gz` を追加すると、採用した候補の作業ファイルもホストに保存します。

```sh
go run ./examples/review -bin ./branches -store .branches \
  -test 'test "$(cat answer)" = 42' 'echo 41 > answer' 'echo 42 > answer'
```

外部のGoモジュールでは `go get github.com/bati668/branches/client@main` で取り込めます。`Client.Fork` で候補を作り、`Client.Review` のコールバックから編集とテストを順に実行します。`Session.Exec` で修正を適用し、`Session.Trial` でテストすると、テストが書き換えたファイルやプロセスの状態は復元されます。テストの終了コードは `*client.CommandError` で判別できます。このエラーをコールバックから返すと修正を破棄し、処理して次の試行に進むこともできます。確定した世代のreceiptを `Client.Adopt` に渡すと、親と候補の世代を再検査して採用します。人の承認を待つ場合は `client.Review` をJSONで保存できます。

アプリ側は標準ライブラリだけで動作し、CGOを無効にしてビルドできます。実行ホストにはBranchesのCLIとQEMUが必要です。`ErrCommitUnconfirmed` が返った場合、確定したかどうかを応答から判断できません。同じ変更を再実行する前に枝の状態を確認してください。[実行可能なサンプル](examples/review/main.go)／[Go API](client)

## 短いツール呼び出しをまとめて確定する

テストの出力を読んで次のコマンドを決める場合は、`session` を使うと1台のVMで試行を続けられます。標準入力にJSONを1行ずつ送り、コマンドが終わるたびに標準出力から結果を1行読みます。各コマンドは新しいシェルで実行します。作業ファイルやバックグラウンドプロセスのメモリは次の呼び出しにも引き継ぎます。

```sh
./branches fork main trial
./branches session trial > trial.ndjson <<'JSON'
{"op":"exec","command":"printf 42 > answer"}
{"op":"exec","command":"cat answer"}
{"op":"exec","command":"test \"$(cat answer)\" = 42"}
{"op":"commit"}
JSON
review=$(jq -er 'select(.event == "committed").receipt' trial.ndjson)
./branches adopt main trial --at "$review"
```

`cat` の応答は `{"event":"result","status":0,"output_b64":"NDI="}` です。標準出力と標準エラーを合わせたバイト列をBase64で返します。この時点で別のクライアントが枝を読むと、開始前の状態が見えます。`commit` に成功すると、新しい世代を示す `committed` とreceiptが返ります。`exec` の失敗、明示的な `abort`、確定前の入力切断、または同じ枝への書き込み競合が起きると、今回の変更は破棄されます。`commit` を送った後に接続を失った場合は、応答を受け取れなくても確定している可能性があります。

実行枠を使うのは最初の `exec` または `trial` からセッション終了までです。人の承認など長い待ち時間に入る前に確定または取り消せば、その間はVMを解放できます。`--timeout SECONDS` はサブコマンドの前に置きます。入力や出力の待機、VMとの通信に適用し、既定値は60秒です。

Apple SiliconとQEMU TCGで同じプロセスに4回問い合わせた20組の計測では、毎回確定した場合の中央値は1,199.53 ms、最後に一度確定した場合は383.59 msでした。セッション内の初回応答は中央値228.10 ms、2回目以降は24.89 msでした。[計測条件と全分位点](RESEARCH.md)

### 同じ状態から複数のテストを実行する

テストが共通のファイルや常駐プロセスを書き換える場合は、`trial` で各テストを実行できます。次の例では初回のテストがファイルを削除して終了コード7を返します。2回目のテストは `prepared` を読み、最後の `commit` は準備したファイルを保存します。

```sh
./branches fork main checks
./branches session checks <<'JSON'
{"op":"exec","command":"echo prepared > fixture"}
{"op":"trial","command":"rm fixture; exit 7"}
{"op":"trial","command":"cat fixture"}
{"op":"commit"}
JSON
```

試行の初期状態は枝の開始時点です。`exec` の後は、次の `trial` が実行直前の状態を保存します。各試行は結果を返す前にそこまで復元し、次の入力を待つ間はゲストのCPUを停止します。試行だけのセッションは `abort` で終了できます。確定するには `exec` の成功が必要です。[比較実験と検証](RESEARCH.md#2026-12-04--independent-trials-in-one-worker)

Goアプリで試行結果だけを使う場合は、`Client.Evaluate` のコールバックから `Session.Trial` を呼びます。`Session.Exec` で共通の入力データを用意しておくこともできます。`Evaluate` が終了すると、準備した状態を含めてVMを破棄します。準備した変更を採用する場合は `Client.Review` を使います。

## ローカルで試す

GoとCコンパイラでCLIをビルドします。例の実行にはjq、QEMUの `qemu-system-aarch64` と `qemu-img`（マシン形式 `virt-9.1` 対応）、curl、bsdtarを使います。macOSではAPFSのクローン、LinuxではGNU cpのreflinkまたはファイルコピーを使います。動作確認環境はApple Silicon、APFS、QEMU 9.1.2です。以下はリポジトリのルートで実行します。Goツールチェーンのバージョンはgo.modに記録しています。

```sh
go build -o branches .
./branches guest .guest
./branches init --kernel .guest/Image --initrd .guest/initrd.gz --max-active 2
./branches turn main 'echo baseline > result'
./branches fork main experiment control
./branches turn --metrics experiment 'echo changed > result; cat result'
./branches turn control 'cat result'
```

`experiment` は `changed`、`control` は `baseline` を返します。保存先の既定値は `.branches/` です。`--store PATH` をサブコマンドの前に指定すると別の保存先を使えます。ゲストのシェルはBusyBoxです。デモ用LinuxカーネルとBusyBoxはAlpineの公式配布物から取得し、ビルド前にSHA-256を照合します。取得済みの入力を使う場合は `./branches guest --cache DIR .guest` を実行します。

## LinuxでKVMを使う

x86_64のLinuxホストで `/dev/kvm` を利用できる場合は、QEMUの `microvm` マシンでamd64ゲストを実行できます。ホストに `qemu-system-x86_64` と `qemu-img` を用意し、専用のストアを初期化します。

```sh
./branches guest --arch amd64 .guest-amd64
./branches --store .branches-kvm init --backend amd64-kvm \
  --kernel .guest-amd64/Image --initrd .guest-amd64/initrd.gz
./branches --store .branches-kvm turn main 'uname -m'
./branches --store .branches-kvm info
```

ソフトウェアエミュレーションで同じゲストを使う場合は、別のストアを `--backend amd64-tcg` で初期化します。x86ストアにはバックエンドとQEMUのバージョンを保存し、復元前にCPUアーキテクチャ、KVMの有効状態、QEMUが報告するバージョンとパッケージ表記が一致することを検査します。ホスト更新時にはチェックポイントを作成したQEMUを保持してください。既存のARM64ストアは従来の `virt-9.1` で復元できます。[QEMUのmicrovm仕様](https://www.qemu.org/docs/master/system/i386/microvm.html)

AMDのx86 Linuxランナーで、同じゲストのプロセスを復元して短いコマンドを実行し、TCGとKVMを各回10組ずつ比較しました。KVMを使うと、応答時間の中央値は初回が427 msから173 msに、再測定では675 msから549 msに短縮しました。チェックポイントの保存とCLI終了までを含めると、初回は490 msから293 msに短縮し、再測定では1,149 msから1,213 msに延びました。[計測条件とp95](RESEARCH.md#2026-12-04--hardware-backed-x86-checkpoints)

## 自分のリポジトリで試す

`init --workspace-tar` にGitアーカイブを渡すと、最初のチェックポイントにソースとテストデータを含められます。初期化時にゲスト内で各ファイルのSHA-256を照合します。以後は、その状態から修正候補を分岐できます。

```sh
project=/path/to/project
scratch=$(mktemp -d)
git -C "$project" archive --format=tar.gz HEAD > "$scratch/workspace.tar.gz"
./branches --store "$scratch/store" init --kernel .guest/Image --initrd .guest/initrd.gz \
  --workspace-tar "$scratch/workspace.tar.gz"
./branches --store "$scratch/store" fork main fix-a fix-b
```

Goのテストがリポジトリのルートにある場合は、Linux用にビルドしたテストバイナリを `git archive --add-file` で追加できます。以下はBranchesのディレクトリから、変更のないGoプロジェクトと既定のARM64ゲストを使う例です。amd64ゲストを使う場合は `GOARCH=amd64` を指定します。

```sh
(cd "$project" && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go test -c -o "$scratch/project.test" .)
git -C "$project" archive --format=tar --add-file="$scratch/project.test" HEAD > "$scratch/tests.tar"
./branches --store "$scratch/tests" init --kernel .guest/Image --initrd .guest/initrd.gz \
  --workspace-tar "$scratch/tests.tar"
./branches --store "$scratch/tests" session main <<'JSON'
{"op":"trial","command":"./project.test"}
{"op":"abort"}
JSON
```

このバイナリが検証するのはホストでコンパイルしたコードです。ゲスト内でGoソースを修正した場合は再ビルドが必要です。テスト自体が `go` や別のコマンドを呼び出す場合は、そのコマンドもゲストに用意します。`git archive` は指定コミットとアーカイブ属性を使い、未追跡のファイルは明示的に追加したものだけを含めます。[Gitの仕様](https://git-scm.com/docs/git-archive)

`--workspace-tar FILE` または `--workspace-tar -` でtar・tar.gzを読み取れます。通常ファイルの実行属性とシンボリックリンクの参照先を保持します。ハードリンクと特殊ファイルは対象外です。ベースゲストには、空の `/work` と検証に使うシェル・BusyBoxコマンドが必要です。展開したファイル、Linux、実行するプログラムは`init --memory-mib` で指定したゲストメモリ（既定192 MiB）を共有します。初期化済みの枝へ後から入力を渡す場合は、1回8 MiBまでの `turn --stdin` を使えます。[実測値とGoテストの検証](RESEARCH.md#2026-12-04--booting-with-a-verified-project-workspace)

## 分岐したVMでGoソースをビルドする

修正候補がいくつもある場合、最初のVMで一度ビルドし、そのキャッシュを含む状態から各候補を分岐できます。次の例ではxxhashのソースをゲスト内でコンパイルします。ルートパッケージのテストには、子プロセスで再び `go test` を起動するインライン化の検査も含まれます。Branchesのディレクトリから実行してください。

```sh
scratch=$(mktemp -d)
git clone --depth 1 --branch v2.3.0 https://github.com/cespare/xxhash.git "$scratch/xxhash"
git -C "$scratch/xxhash" archive --output="$scratch/xxhash.tar" 998dce232f17418a7a5721ecf87ca714025a3243
./branches guest --go --cache "$scratch/assets" "$scratch/go-guest"
./branches --store "$scratch/go-store" init --memory-mib 1024 --export-transport virtio \
  --kernel "$scratch/go-guest/Image" --initrd "$scratch/go-guest/initrd.gz" \
  --workspace-tar "$scratch/xxhash.tar"
./branches --store "$scratch/go-store" --timeout 540 turn main 'go test -count=1 .'
./branches --store "$scratch/go-store" fork main candidate
```

Linuxのx86 KVMで実行する場合は、`guest` に `--arch amd64`、`init` に `--backend amd64-kvm` を追加します。ゲストにはSHA-256を照合したGo 1.26.11を同梱し、`CGO_ENABLED=0`、`GOPROXY=off`、`GOTOOLCHAIN=local` を設定します。外部モジュールが必要なプロジェクトは、vendorディレクトリもアーカイブに含めてください。統合テストではハッシュのseedを無視する変更を棄却し、新しいテストと上流テストの両方が通った候補を親に戻します。[統合テスト](compiler_test.go)

## レビューしたファイルをホストに取り出す

テストで確定した候補の世代を指定して、ゲストの `/work` をtar.gzとして取り出せます。次の例の `review` はテスト成功時に受け取った候補のreceiptです。採用後の親から取り出す場合は、`adopt` が返した親のreceiptを指定します。

```sh
./branches export fix-a --at "$review" accepted.tar.gz
tar -tzf accepted.tar.gz
```

Goアプリからは `c.Export(ctx, reviewed, "accepted.tar.gz")` を呼べます。開始時に枝が別の世代に進んでいれば失敗します。取得中に枝が進んでも、選択済みの世代のコピーから読み続けます。ホストとゲストで圧縮データのSHA-256が一致した時点でファイルを公開し、既存の出力先は上書きしません。 大きなアーカイブには、`export` の前に `--timeout 秒数` を指定して転送時間を確保できます。[転送時間の実測](RESEARCH.md#2026-12-04--taking-reviewed-source-back-to-the-host)

対象は `/work` のファイルとシンボリックリンクです。メモリや実行中のプロセスはVMのチェックポイントに保存されます。コピーしたVMを再開してtarを実行するため、複数ファイルを同じ時点の内容として取り出すには、書き込みを止めてからレビューを確定してください。[取り出したGoソースをホストで再ビルドするテスト](compiler_test.go)

大きな成果物を扱う場合は、ストアの初期化時に `--export-transport virtio` を指定できます。書き出し時に専用のvirtioポートをホストのUnixソケットへ接続し、圧縮したデータをバイナリで送ります。通常のワーカーではこのポートの出力先を破棄用デバイスにします。付属のLinuxゲストはARM64のPCIとx86 microVMのMMIOに対応し、初期化時にポートを認識できることを確かめます。既存ストアは従来のコンソールを使います。`branches info` で設定を確認でき、virtioストアでも `export --via console` と指定すればコンソールを使えます。virtioストアを開くにはストア形式4に対応したCLIが必要です。 [同じチェックポイントでの比較結果](RESEARCH.md#2026-12-04--moving-reviewed-artifacts-over-virtio)

## 休止・分岐の仕組み

`--max-active` で指定した実行枠がすべて使用中のとき、既定ではすぐにエラーが返ります。`./branches turn --wait 2s candidate 'cat answer'` や `./branches session --wait 500ms candidate` を使うと、同じCLIプロセスで空き枠を待てます。待機中はVMを起動せず、イメージも複製しません。枠を要求した時点の世代を記録し、実行前に別の書き手が枝を更新した場合や同名の枝が作り直された場合は、そのコマンドを取り消します。待ち時間の上限は `--wait` とVMの残り時間の短い方です。複数の待機プロセスがある場合、実行順はホストのロックを取得した順になります。


| 操作 | 保存状態と実行資源 |
| --- | --- |
| `init` | Linuxを一度起動し、ゲストの初期プロセスがコマンドを受信できる時点でCPU、RAM、VMデバイスと仮想ディスクの状態を保存します。 |
| `fork SOURCE NAMES…` | 親が最後に確定したチェックポイントを参照する分岐名を、SQLiteの1トランザクションで追加します。名前が衝突したバッチは全件取り消します。 |
| `turn NAME COMMAND` | 実行枠を取得し、チェックポイントの作業用コピーをVMに復元します。コマンドが成功すると、新しい状態をディスクに同期してから分岐の参照先を更新します。同じ分岐への書き込みが競合した場合、古い世代を読んだ側は失敗します。 |
| `drop NAMES…` / `gc` | 分岐名をまとめて削除します。gcは実行中のターンの終了を待ち、どの分岐も参照しなくなったイメージを回収します。 |

各ターンはゲスト内に新しいシェルを起動します。先に起動したバックグラウンドプロセスとそのメモリは復元されます。デモの作業ディレクトリはゲストのRAM上にあります。標準出力と標準エラーは合わせて1 MiBまでです。コマンドの失敗、時間切れ、呼び出し元の終了時には、直前に確定したチェックポイントから再試行できます。上限を超える同時実行要求は呼び出し元にエラーを返します。実行枠はホストのファイルロックで管理し、待機中の分岐は枠を使いません。

## 実機で再現する検証

```sh
BRANCHES_GUEST=.guest BRANCHES_SAMPLES=20 go test -count=1 -v -run TestVMLifecycle .
```

検証では、ゲスト内でFIFOを読むプロセスを起動し、そのシェル変数に41を保持させます。同じ状態から2枝を並行起動し、一方に1、もう一方に9を加え、42と50が返ること、親が41を保持することを確認します。あわせて、ファイル変更の独立性、同じ枝への同時更新、失敗ターンの取り消し、呼び出し元の強制終了、実行枠の上限、古いイメージの回収を検証します。

負荷計測では1,000枝を一括登録し、その時点でqcow2イメージ数が増えないことを確認します。その後、未実行の枝を1件ずつ復元します。`guest_response_ms` は作業用コピーの作成開始からゲストの応答受信まで、`turn_total_ms` は新しいチェックポイントの確定と結果出力までです。これらのターン計測はCLI起動を除きます。分岐と初回起動はCLIの呼び出し全体も計測します。

Go移植前のApple Silicon上の1回の実測値を以下に示します。ARM64ゲストは1 vCPU・192 MiB、QEMU 9.1.2のTCG、APFS、同時実行枠は2です。起動済みテンプレートをローカルディスクに置き、分位点は未実行の20枝を順に起動して求めました。

| 操作 | 実測 |
| --- | ---: |
| 初回Linux起動から初期チェックポイント確定まで（CLI起動込み） | 1,096 ms |
| 1,000枝の一括登録 | トランザクション3.49 ms、CLI起動込み54.21 ms |
| 一括登録による新規VMイメージ | 0個 |
| ゲストのコマンド応答受信まで | p50 270.07 ms、p95 278.23 ms |
| ターンのチェックポイント確定・結果出力まで | p50 392.34 ms、p95 447.27 ms |

## 形式検証

セッションについては、試行を何回挟んでも確定の可否が変わらないこと、失敗した `exec` や取り消しの後で確定できないことなどを証明しています。`BRANCHES_LEAN=1 go test -count=1 -v -run TestSessionConformance .` で、4つの状態と5つのイベントの全20通りをGoの実装と照合します。[セッションのLeanモデル](formal/Session.lean)／[照合と実VMのテスト](session_test.go)

Lean 4.13.0で `BRANCHES_LEAN=1 go test -count=1 -v -run TestLeanConformance .` を実行すると、採用条件、選択したイメージの一致、古い候補・親の拒否、同じ親からの二重採用の排除、対象外の枝の保存を検査します。Leanモデルから生成した入力を実際のSQLite更新に渡し、成否と確定後の状態を照合します。VMの復元とプロセスの状態は別途実機で検査します。[Leanモデル](formal/Adopt.lean)／[実装との照合](store_test.go)

## 適用範囲と次の実験

このバージョンは、信頼できる利用者がローカルで状態管理を検証するための研究用実装です。ゲストに仮想NICやホスト共有ディレクトリを接続しません。CPU実行にはQEMUのTCGまたはLinux KVMを使います。敵対的コードを扱うマルチテナントサービスの隔離保証は未検証です。ホスト上のストアとチェックポイントは信頼できる所有者が管理します。VMイメージには親のメモリが含まれるため、親に入れた秘密も子が引き継ぎます。[QEMUのセキュリティモデル](https://www.qemu.org/docs/master/system/security.html)

2つの実行枠で4枝が4回ずつ呼び出した実験では、250 ms間隔ではセッションを保持する方が速く、750 ms間隔では毎回確定して解放する方が速くなりました。各条件は5組の実測です。リクエストの到着頻度やVMの復元時間が異なれば、結果も変わります。Kubernetesのwarm poolとの比較は今後の検証項目です。[実験条件と計測表](RESEARCH.md#2026-12-04--four-branches-sharing-two-workers)

KVMを本番で使うための検証項目には、ゲストごとの権限・CPU・メモリ上限、分岐後のIDと乱数の独立性があります。Firecrackerとの比較も今後の課題です。複数ホストへの拡張では、同じチェックポイントをキャッシュしたワーカーへの配置、ワーカー喪失時の復旧、古い実行世代からの書き込み拒否を検証します。単一ホストの一括登録の速さから、分散環境の起動スループットを推定することはできません。

このソースコードはMITライセンスです。QEMU、Linux、BusyBoxはそれぞれのライセンスに従います。
