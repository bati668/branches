# Branches

Linuxで実行中のプロセスと作業ファイルを保存し、同じ時点から複数の試行を始めるための単一ホスト向けCLIです。分岐を作るときはチェックポイントへの参照だけを記録します。コマンドを渡した分岐だけがVMを使い、成功したターンの最後に再び状態を保存してVMを終了します。

たとえば、テストランナーが依存関係を読み込んだところで親の状態を保存し、修正案を100通り登録できます。そのうち2案だけを試す場合、残り98案のためにVMを起動したりメモリを予約したりする必要はありません。

## テストした状態を親に採用する

同じ初期状態から複数の案を試し、選んだ案のファイルと実行中のプロセスを親に引き継げます。成功したターンは `--metrics` で、そのターンが確定した時点の識別子（receipt）を返します。`adopt` は候補の識別子が一致し、かつ親が分岐時点の状態を保っている場合に、親の参照先を1トランザクションで更新します。採用の際に新しいVMやイメージを作る必要はありません。

```sh
python3 branches.py fork main fix-a fix-b
python3 branches.py turn --metrics fix-a 'echo 42 > answer; test "$(cat answer)" = 42' 2> review.json
review=$(python3 -c 'import json; print(json.load(open("review.json"))["receipt"])')
python3 branches.py adopt main fix-a --at "$review"
python3 branches.py turn main 'cat answer'
```

`review.json` は成功した検査が返したものを使います。後から `head` で読み直すと、その間に別の処理が書いた世代を選ぶことがあります。旧版のストアは自動移行します。旧版で作った枝の親子関係は記録されていないため、採用に使う候補は移行後に `fork` して作ります。

## ローカルで試す

Python 3.8以上、QEMUの `qemu-system-aarch64` と `qemu-img`（マシン形式 `virt-9.1` 対応）、curl、bsdtarを使います。macOSではAPFSのクローン、LinuxではGNU cpのreflinkまたはファイルコピーを使います。動作確認環境はApple Silicon、APFS、QEMU 9.1.2です。以下はリポジトリのルートで実行します。

```sh
python3 demo/build_guest.py .guest
python3 branches.py init --kernel .guest/Image --initrd .guest/initrd.gz --max-active 2
python3 branches.py turn main 'echo baseline > result'
python3 branches.py fork main experiment control
python3 branches.py turn --metrics experiment 'echo changed > result; cat result'
python3 branches.py turn control 'cat result'
```

`experiment` は `changed`、`control` は `baseline` を返します。保存先の既定値は `.branches/` です。`--store PATH` をサブコマンドの前に指定すると別の保存先を使えます。ゲストのシェルはBusyBoxです。デモ用LinuxカーネルとBusyBoxはAlpineの公式配布物から取得し、ビルド前にSHA-256を照合します。取得済みの入力を使う場合は `demo/build_guest.py` に `--cache DIR` を渡します。

## 休止・分岐の仕組み

| 操作 | 保存状態と実行資源 |
| --- | --- |
| `init` | Linuxを一度起動し、ゲストの初期プロセスがコマンドを受信できる時点でCPU、RAM、VMデバイスと仮想ディスクの状態を保存します。 |
| `fork SOURCE NAMES…` | 親が最後に確定したチェックポイントを参照する分岐名を、SQLiteの1トランザクションで追加します。名前が衝突したバッチは全件取り消します。 |
| `turn NAME COMMAND` | 実行枠を取得し、チェックポイントの作業用コピーをVMに復元します。コマンドが成功すると、新しい状態をディスクに同期してから分岐の参照先を更新します。同じ分岐への書き込みが競合した場合、古い世代を読んだ側は失敗します。 |
| `drop NAMES…` / `gc` | 分岐名をまとめて削除します。gcは実行中のターンの終了を待ち、どの分岐も参照しなくなったイメージを回収します。 |

各ターンはゲスト内に新しいシェルを起動します。先に起動したバックグラウンドプロセスとそのメモリは復元されます。デモの作業ディレクトリはゲストのRAM上にあります。標準出力と標準エラーは合わせて1 MiBまでです。コマンドの失敗、時間切れ、呼び出し元の終了時には、直前に確定したチェックポイントから再試行できます。上限を超える同時実行要求は呼び出し元にエラーを返します。実行枠はホストのファイルロックで管理し、待機中の分岐は枠を使いません。

## 実機で再現する検証

```sh
python3 demo/verify.py .guest --samples 20
```

検証では、ゲスト内でFIFOを読むプロセスを起動し、そのシェル変数に41を保持させます。同じ状態から2枝を並行起動し、一方に1、もう一方に9を加え、42と50が返ること、親が41を保持することを確認します。あわせて、ファイル変更の独立性、同じ枝への同時更新、失敗ターンの取り消し、呼び出し元の強制終了、実行枠の上限、古いイメージの回収を検証します。

負荷計測では1,000枝を一括登録し、その時点でqcow2イメージ数が増えないことを確認します。その後、未実行の枝を1件ずつ復元します。`guest_response_ms` は作業用コピーの作成開始からゲストの応答受信まで、`turn_including_checkpoint_ms` は新しいチェックポイントの確定と結果出力までです。どちらもCLIプロセスの起動時間を除きます。`fork_batch_cli_ms` と `bootstrap_cli_ms` はCLI起動を含みます。

Apple Silicon上の1回の実測値を以下に示します。ARM64ゲストは1 vCPU・192 MiB、QEMU 9.1.2のTCG、APFS、同時実行枠は2です。起動済みテンプレートをローカルディスクに置き、分位点は未実行の20枝を順に起動して求めました。

| 操作 | 実測 |
| --- | ---: |
| 初回Linux起動から初期チェックポイント確定まで（CLI起動込み） | 1,096 ms |
| 1,000枝の一括登録 | トランザクション3.49 ms、CLI起動込み54.21 ms |
| 一括登録による新規VMイメージ | 0個 |
| ゲストのコマンド応答受信まで | p50 270.07 ms、p95 278.23 ms |
| ターンのチェックポイント確定・結果出力まで | p50 392.34 ms、p95 447.27 ms |

## 形式検証

Lean 4.13.0で `python3 formal/conformance.py` を実行すると、採用条件、選択したイメージの一致、古い候補・親の拒否、同じ親からの二重採用の排除、対象外の枝の保存を検査します。Leanモデルから生成した入力を実際のSQLite更新に渡し、成否と確定後の状態を照合します。VMの復元とプロセスの状態は別途実機で検査します。[Leanモデル](formal/Adopt.lean)／[実装との照合](formal/conformance.py)

## 適用範囲と次の実験

このバージョンは、信頼できる利用者がローカルで状態管理を検証するための研究用実装です。ゲストに仮想NICやホスト共有ディレクトリを接続しません。QEMU TCGによるCPUエミュレーションを使用しており、敵対的コードを扱うマルチテナントサービスの隔離保証は対象外です。ホスト上のストアとチェックポイントは信頼できる所有者が管理します。VMイメージには親のメモリが含まれるため、親に入れた秘密も子が引き継ぎます。[QEMUのセキュリティモデル](https://www.qemu.org/docs/master/system/security.html)

次の比較実験では、同じLinuxゲストとツール列を、常駐ワーカー、Kubernetesのwarm pool、今回のオンデマンド復元で動かします。待ち時間と実際に起動する枝の割合を変え、要求から結果までのp95、同時稼働メモリ、チェックポイント容量を測ります。その結果から、連続呼び出しの間だけVMを保持する条件を決めます。

本番用バックエンドの候補はLinux KVMとFirecrackerです。導入時にはゲストごとの権限・CPU・メモリ上限、分岐後のIDと乱数の独立性を検証します。複数ホストへの拡張では、同じチェックポイントをキャッシュしたワーカーへの配置、ワーカー喪失時の復旧、古い実行世代からの書き込み拒否を検証します。単一ホストの一括登録の速さから、分散環境の起動スループットを推定することはできません。

このソースコードはMITライセンスです。QEMU、Linux、BusyBoxはそれぞれのライセンスに従います。
