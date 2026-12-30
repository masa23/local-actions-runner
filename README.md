# ローカル GitHub Actions Runner

非公開リポジトリ向けの使い捨て Runner です。ホスト側の Go コントローラーが GitHub の Runner Scale Set を登録・監視し、ジョブが割り当てられると VM を起動します。VM 内の公式 GitHub Actions Runner が JIT 設定で1件だけ実行し、終了後に VM と書き込み用ディスクを削除します。

## 仕様と運用構成

| 項目 | 仕様 |
| --- | --- |
| バックエンド | Apple Silicon Mac の Tart、または Linux の QEMU/KVM。YAML の `backend` で選択 |
| リポジトリ | 1プロセスで `repositories` に列挙した非公開リポジトリを監視 |
| 同時実行 | Tart は1ジョブ。QEMU はホスト全体の `max_concurrent_jobs` と合計メモリ上限で制御。同じホストのコントローラーはローカル `work_dir` と上限設定を共有 |
| VM の既定値 | Tart は12 vCPU・8 GiB。QEMU は8 vCPU・4 GiB。YAML の `resources` で変更可能 |
| ディスク | Tart はベース VM の APFS クローン、QEMU は読み取り専用ベース QCOW2 に対するジョブ専用オーバーレイ |
| 設定の反映 | `SIGHUP` で再読込。実行中のジョブと VM の後片付けが終わってから、候補設定の全リポジトリの初回ポーリング応答を最大3分待機。失敗または時間切れの場合は旧設定で監視を再開 |
| 切断時 | GitHub の監視接続が切れた場合は、実行中 VM を維持したまま再接続。再接続時に割り当て件数だけが返った場合は、ジョブの個別通知を待つ |
| 終了済みの割当 | 共有スロットの確保後、VM 起動前にワークフローの状態を再確認。完了済みの割当は確認済みとして処理し、再配送されても VM を起動しない。同じ run ID の再実行は現在の状態で判断 |
| ジョブ待ち VM の回収 | Runner 個別の状態を30秒間隔で確認し、一覧取得と API 障害時の再試行待ちは同じリポジトリ内で共有。5分間継続して online・非 busy、または登録なしの場合は、キャッシュを使わず実行中・待機中ジョブと Runner の状態を再確認して回収。API 障害・offline・busy の場合は保持 |
| Tart の実行上限 | VM の準備から Runner 終了まで既定で7時間。 `tart.vm_timeout` で変更可能 |
| QEMU の終了待ち | JIT 設定を渡した後にゲストの終了通知を待つ上限は既定で6時間。`qemu.job_timeout` で変更可能 |

以下はバックエンドごとの実機検証の範囲です。

| 構成 | 確認した範囲 |
| --- | --- |
| Mac ARM64、ホスト macOS 27.3.1、ゲスト macOS 26.6.2、Tart 2.43.0、Softnet 0.26.0 | GitHub Actions の実ジョブ成功、Tart クローン削除、ゲストから GitHub への HTTPS 接続、ホストの LAN 側 IPv4 上の試験用サービスへの接続遮断を確認。ジョブ処理中に受けた SIGHUP 後の監視再開は以前の版で確認済み |
| Debian 13.8 ARM64、QEMU 10.0.13、KVM | 2 vCPU・2 GiB のゲストを起動し、GitHub Actions の実ジョブ成功、ゲストから GitHub への HTTPS 接続、QEMU プロセスの終了と差分ディスクの削除を確認。別の実ゲスト試験で、ホスト側から接続可能な試験用 TCP 443 がゲストからは遮断されることを確認 |
| Linux x86-64 | CI でビルド |

## ファイル構成

| パス | 内容 |
| --- | --- |
| [go.mod](go.mod)、[go.sum](go.sum) | Go モジュールと依存関係 |
| [cmd/local-actions-scaleset/](cmd/local-actions-scaleset/) | コントローラーとバックエンドの実装、単体テスト |
| [scripts/mac-runner.sh](scripts/mac-runner.sh) | Tart のクローン・起動・削除 |
| [scripts/qemu-network.sh](scripts/qemu-network.sh) | Linux ホストのネットワーク設定・検証 |
| [scripts/qemu-guest-runner.sh](scripts/qemu-guest-runner.sh) | Linux ゲストで公式 Runner を起動 |
| [tests/](tests/) | ホストのネットワークを変更せずに実行するシェルテスト |
| [examples/runner.yaml](examples/runner.yaml) | Tart / QEMU の設定例 |
| [SECURITY.md](SECURITY.md) | 脆弱性の報告方法 |

以下の Mac の手順では、利用者の実行用ディレクトリに `~/Library/Application Support/LocalActionsRunner/` を使います。`managed/` に設定・実行ファイル・監視ログ、`tart-home/vms/` にベース VM とジョブ VM、ルート直下に `runner-slot.lock` と VM ごとのログを配置します。Linux の例では実行用ディレクトリを `/var/lib/gha-runner` とし、サービスのログは systemd のジャーナルで確認します。

## 共通の準備

プロジェクト直下からコントローラーをビルドします。Go のバージョンは [go.mod](go.mod) を参照してください。

```sh
go test ./...
go build -trimpath -o ./local-actions-scaleset ./cmd/local-actions-scaleset
```

コントローラー専用の Fine-grained personal access token を作成し、アクセス対象を `repositories` に指定する非公開リポジトリに絞ります。リポジトリ権限はワークフロー参照に `Actions: Read-only`、Runner 登録に `Administration: Read and write` を使います。トークンの有効期限と更新手順も決めてください。 [トークンを作成する手順](https://docs.github.com/en/authentication/keeping-your-account-and-data-secure/managing-your-personal-access-tokens#creating-a-fine-grained-personal-access-token) · [Runner 登録に必要な権限](https://docs.github.com/en/rest/actions/self-hosted-runners#create-a-registration-token-for-a-repository)

Fine-grained PAT の Resource owner は個人または組織のどちらか1つです。所有者が異なるリポジトリは、所有者ごとのトークンと設定でコントローラーを分けます。同じホストで同時実行の上限を共有する場合は、各コントローラーに同じローカル `work_dir` と同じ台数を指定します。組織のポリシーで承認が必要なトークンは、承認後に使用します。 [Fine-grained PAT の制約](https://docs.github.com/en/authentication/keeping-your-account-and-data-secure/managing-your-personal-access-tokens#fine-grained-personal-access-tokens)

トークンはコントローラーのアカウントが所有するモード `0600` のローカルファイルに1行で保存し、`gh_token_file` に絶対パスを指定します。YAML にはファイル名だけを記載します。トークンファイルは Git の作業ツリー、ゲスト、配布物の外に置きます。設定済みの GitHub CLI 認証を使う場合は `gh_token_file` を省略できます。

[設定例](examples/runner.yaml) から `runner.yaml` を作り、ホストごとの絶対パスと `repositories` を指定します。例のリポジトリ名は、自分が管理するリポジトリに置き換えてください。`work_dir` は Runner を動かす専用アカウントだけがアクセスできるように `chmod 0700` を設定します。

```yaml
max_concurrent_jobs: 1
resources:
  vcpus: 12
  memory_mib: 8192
repositories:
  - repo: OWNER/FIRST_REPO
    scale_set: local-mac-scale
  - repo: OWNER/SECOND_REPO
    scale_set: local-mac-scale
```

GitHub のワークフローでは `runs-on` に対象リポジトリの `scale_set` と同じ名前を指定します。Linux 用には `local-linux-scale` など別名を使います。本番と並行して試験する場合は、試験用の Scale Set 名を分けます。既存の Scale Set を再利用する場合は、GitHub 上のラベルと YAML のラベルを一致させてください。ラベル構成を変更するときは、別名の Scale Set を設定してワークフローを切り替えます。

受け付けるのは対象の非公開リポジトリで起点リポジトリを確認できたジョブです。JIT は Scale Set 単位で発行されます。ワークフロー、チェックアウトするコード、利用する Actions は、リポジトリ側でも信頼済みのものに制限してください。特に `pull_request_target` で外部コントリビューター由来のコードを実行する構成は、この Runner の運用対象から外してください。 [GitHub のセキュリティガイド](https://docs.github.com/en/actions/reference/security/secure-use) · [pull_request_target の安全な利用](https://docs.github.com/en/actions/reference/security/securely-using-pull_request_target)

```yaml
jobs:
  smoke:
    runs-on: local-mac-scale
    steps:
      - run: uname -a
```

## Mac のセットアップ

### Tart、Softnet、ベース VM

macOS 26 以上の Apple Silicon Mac に `gh` と、配布元から取得した署名済み Tart を用意します。以下の `/path/to/Tart.app` は、取得したアプリのパスに置き換えてください。 [Softnet の動作要件](https://github.com/openai/softnet/blob/0.26.0/README.md#installing) · [Tart のリリース](https://github.com/openai/tart/releases)

```sh
support="$HOME/Library/Application Support/LocalActionsRunner"
install -d -m 0700 "$support" "$support/managed" "$support/tart-home/vms"
ditto /path/to/Tart.app "$support/tart.app"
codesign --verify --strict "$support/tart.app"
export TART_HOME="$support/tart-home"
```

Tart で使用する macOS ベース VM を利用者側で用意し、この `TART_HOME` に配置します。VM の名前を `tart.base_vm` に設定し、停止状態にしてください。Tart Guest Agent が動作すること、`tart exec` のゲストユーザーが `sudo -n` で初期設定できること、ネットワークサービス名が `Ethernet` であることが前提です。ジョブ実行用の非管理者 `gha-ci` は起動スクリプトがクローン内に作ります。

Softnet 0.26.0 のアーカイブを取得します。インストーラーが root 所有の作業領域でアーカイブの SHA-256 と実行ファイルの署名を検証し、検証したバイナリを `/Library/LocalActionsRunner/bin/softnet` に配置します。 [Softnet 0.26.0](https://github.com/openai/softnet/releases/tag/0.26.0)

```sh
curl -fL -o "$support/softnet.tar.gz" \
  https://github.com/openai/softnet/releases/download/0.26.0/softnet.tar.gz
LOCAL_ACTIONS_RUNNER_WORK_DIR="$support" bash -p scripts/mac-runner.sh install-network
```

VM は Softnet で指定のプライベート IPv4・リンクローカル・`100.64.0.0/10` を遮断し、ゲストの Ethernet では IPv6 を無効化します。LAN や VPN が使う公開 IPv4 の範囲は、`tart.blocked_ipv4_cidrs` にネットワーク単位で追加してください。

### 設定と LaunchAgent

ビルド済みコントローラーと同じ版の `mac-runner.sh` を一緒にインストールします。Tart バックエンドは設定項目にかかわらず、起動時と VM の起動前にスクリプトの v1 プロトコル対応を確認します。既存環境を更新する場合は、ジョブの完了を待ち、サービス停止中にコントローラーとスクリプトの両方を入れ替えてから起動します。

```sh
install -m 0700 ./local-actions-scaleset "$support/managed/"
install -m 0700 scripts/mac-runner.sh "$support/managed/"
```

`$support/managed/runner.yaml` には共通の項目に加えて、以下を設定します。パスは実際のものに置き換えます。YAML 内では `$HOME` や `~` を展開しません。

```yaml
backend: tart
work_dir: "/Users/YOUR_USER/Library/Application Support/LocalActionsRunner"
gh_path: /opt/homebrew/bin/gh
gh_token_file: "/Users/YOUR_USER/Library/Application Support/LocalActionsRunner/managed/github-token"
tart:
  base_vm: gha-tahoe-base
  script_path: "/Users/YOUR_USER/Library/Application Support/LocalActionsRunner/managed/mac-runner.sh"
  vm_timeout: 7h
  # LAN や VPN に公開 IPv4 がある場合に、そのネットワークを指定します。
  # blocked_ipv4_cidrs: [203.0.113.0/24]
```

初回は、ログイン中のユーザーとして次の手順で LaunchAgent を登録します。既に登録済みの環境では、下の「日常の操作」を使います。

```sh
(
  set -eu
  support="$HOME/Library/Application Support/LocalActionsRunner"
  label=com.local.actions.scalesets
  dir="$HOME/Library/LaunchAgents"
  plist="$dir/$label.plist"

  "$support/managed/local-actions-scaleset" \
    -config "$support/managed/runner.yaml" -check-config
  mkdir -p "$dir"
  test ! -e "$plist"
  plutil -create xml1 "$plist"
  plutil -insert Label -string "$label" "$plist"
  plutil -insert ProgramArguments -xml '<array/>' "$plist"
  plutil -insert ProgramArguments.0 -string "$support/managed/local-actions-scaleset" "$plist"
  plutil -insert ProgramArguments.1 -string -config "$plist"
  plutil -insert ProgramArguments.2 -string "$support/managed/runner.yaml" "$plist"
  plutil -insert WorkingDirectory -string "$support" "$plist"
  plutil -insert RunAtLoad -bool true "$plist"
  plutil -insert KeepAlive -xml '<dict><key>SuccessfulExit</key><false/></dict>' "$plist"
  plutil -insert ThrottleInterval -integer 30 "$plist"
  plutil -insert StandardOutPath -string "$support/managed/scalesets.out.log" "$plist"
  plutil -insert StandardErrorPath -string "$support/managed/scalesets.err.log" "$plist"
  chmod 0600 "$plist"
  plutil -lint "$plist"
  launchctl enable "gui/$(id -u)/$label"
  launchctl bootstrap "gui/$(id -u)" "$plist"
)
```

## Linux のセットアップ

### QEMU ホスト

KVM と、ホストのアーキテクチャに合う QEMU（`qemu-system-x86_64` または `qemu-system-aarch64`）、`qemu-img`、`iproute2`、`nftables`、`jq`、`sudo`、`gh` を用意します。Debian ARM64 の試験では `qemu-system-arm`、`qemu-utils`、`qemu-efi-aarch64`、`ipxe-qemu` を使用しました。

非 root の専用ユーザー `gha-runner` を作り、`/dev/kvm` にアクセスできるグループに追加します。以下はグループ名が `kvm` の新規セットアップ例です。ホームと `work_dir` に `/var/lib/gha-runner` を使います。

```sh
sudo useradd --system --create-home --home-dir /var/lib/gha-runner \
  --groups kvm --shell /bin/bash gha-runner
sudo chmod 0700 /var/lib/gha-runner
```

コントローラーとネットワークヘルパーを配置します。再起動時にも必要なため、IPv4 転送はホストの sysctl 設定に登録します。

```sh
printf 'net.ipv4.ip_forward = 1\n' |
  sudo tee /etc/sysctl.d/70-local-actions-qemu.conf >/dev/null
sudo sysctl -p /etc/sysctl.d/70-local-actions-qemu.conf
sudo install -m 0755 ./local-actions-scaleset /usr/local/bin/
sudo install -o root -g root -m 0755 scripts/qemu-network.sh /usr/local/sbin/local-actions-qemu-network
sudo install -d -m 0755 /etc/local-actions /etc/netns/gha-qemu
printf 'nameserver 1.1.1.1\nnameserver 9.9.9.9\n' |
  sudo tee /etc/netns/gha-qemu/resolv.conf >/dev/null
```

`visudo` で専用ユーザーに次の確認コマンドを許可します。

```sudoers
gha-runner ALL=(root) NOPASSWD: /usr/local/sbin/local-actions-qemu-network check
```

ヘルパーは、指定した uplink に IPv4 のデフォルトゲートウェイが1つあることを前提に、`gha-qemu` 名前空間とスロット別の TAP を構成します。ホストの CPU とメモリに合わせて `max_concurrent_jobs` を決め、ネットワークユニットの `setup` に同数以上を `--slots` で指定します。`--slots` の既定値は1です。各ゲストには `198.18.0.0/16` から順に `/30` を割り当て、ホストとの接続には `198.19.0.0/30` を使います。ホストの経路に現れない LAN・VPN の公開 IPv4 範囲は、オプションの後ろに CIDR で指定します。

ホスト側と名前空間側の両方で nftables を使い、ホスト・プライベート網・指定 LAN への接続、IPv6、新規着信を遮断します。外向きは公開 IPv4 宛ての HTTPS と指定リゾルバーへの DNS を許可します。ホストに別の転送フィルターがある場合は、許可する転送経路をそちらにも反映してください。QEMU は停止状態で起動し、両方のネットワーク設定を検証してからゲスト CPU を開始します。実行中の再検証に失敗した場合は VM を停止します。

各 TAP には `tc` の ingress フィルターも設置します。nftables の規則が消えても、ゲストの送信元アドレスを制限し、他のスロットや遮断対象のネットワーク宛てのパケットを TAP で遮断します。複数スロットではこのフィルターを検証できる版のヘルパーが必要です。既存環境を更新する場合はジョブ終了後にコントローラーを停止し、バイナリとヘルパーを同時に更新してから、Runner 専用ネットワークを再構成します。

Linux で入口フィルターを実カーネルで検証するには、`iproute2`、`iputils-ping`、`nftables`、`jq` がある環境で `sudo bash tests/qemu-network-ingress.sh` を実行します。試験用インターフェースと規則は、コマンドが作る一時的なネットワーク名前空間に置かれます。

### Linux ゲストイメージ

1. ホストと同じ CPU アーキテクチャの Linux QCOW2 を準備します。ARM64 は EFI フォールバックから起動できるイメージと、対応する AAVMF ファームウェアが必要です。起動方式に合わせて YAML の `qemu.firmware` を設定します。
2. ゲスト内の `/opt/actions-runner` に公式 GitHub Actions Runner とランタイム依存関係をインストールします。非 root ユーザーとグループ `gha-ci` を作り、このディレクトリを書き込めるようにします。 [公式 Runner のリリース](https://github.com/actions/runner/releases)
3. [qemu-guest-runner.sh](scripts/qemu-guest-runner.sh) をゲストの `/usr/local/libexec/local-actions-guest-runner` に root 所有・モード `0755` で配置します。
4. ゲスト NIC は MAC `52:54:00:47:48:41`、IPv4 `198.18.0.2/30`、ゲートウェイ `198.18.0.1` を使います。DNS を `1.1.1.1` と `9.9.9.9` に設定し、自動 IPv6 設定を無効にします。systemd-networkd を使う場合は、下の例をゲストの `/etc/systemd/network/20-local-actions.network` に保存し、systemd-networkd と対応する DNS リゾルバーを有効にします。
5. ゲストの `/etc/udev/rules.d/70-local-actions-jit.rules` と systemd ユニットを次のように作り、サービスを有効化します。イメージを停止し、ホスト側ではコントローラーから読み取り専用にします。

Netplan を使うゲストでは、ホストで用意した枠数を `guest-netplan` に渡すと、必要な MAC アドレスと IPv4 の組み合わせを一括生成できます。たとえば10枠分を生成するには次のようにします。

```sh
bash scripts/qemu-network.sh guest-netplan 10 > 60-local-actions.yaml
```

生成したファイルをゲストの `/etc/netplan/` にモード `0600` で保存し、対象 NIC に DHCP を設定する既存の定義を外します。QEMU がスロットの MAC を指定し、その MAC の設定だけがゲスト内で適用されます。systemd-networkd を直接使うゲストでも、生成結果から各スロットの値を確認できます。

| スロット | MAC | IPv4 | ゲートウェイ |
| --- | --- | --- | --- |
| 1 | `52:54:00:47:48:41` | `198.18.0.2/30` | `198.18.0.1` |
| 5 | `52:54:00:47:48:45` | `198.18.0.18/30` | `198.18.0.17` |
| 10 | `52:54:00:47:48:4a` | `198.18.0.38/30` | `198.18.0.37` |

```ini
[Match]
MACAddress=52:54:00:47:48:41

[Network]
Address=198.18.0.2/30
Gateway=198.18.0.1
DNS=1.1.1.1
DNS=9.9.9.9
LinkLocalAddressing=no
IPv6AcceptRA=no
```

```udev
SUBSYSTEM=="virtio-ports", ATTR{name}=="org.localactions.jit", SYMLINK+="virtio-ports/org.localactions.jit", GROUP="gha-ci", MODE="0660", TAG+="systemd"
```

`/etc/systemd/system/local-actions-guest-runner.service`

```ini
[Unit]
Description=Run a single GitHub Actions job
Wants=network-online.target
After=network-online.target

[Service]
Type=oneshot
User=gha-ci
Group=gha-ci
WorkingDirectory=/opt/actions-runner
ExecStart=/usr/local/libexec/local-actions-guest-runner
TimeoutStartSec=infinity
StandardOutput=journal+console
StandardError=journal+console

[Install]
WantedBy=multi-user.target
```

ゲスト内で `systemctl enable local-actions-guest-runner.service` を実行します。JIT 設定は、起動後に VM 専用の仮想シリアル経由で受け取ります。

### 設定と systemd

ホストの `/etc/local-actions/runner.yaml` を作ります。以下は ARM64 の例です。x86-64 では、ホストのアーキテクチャに合うベースイメージと起動方式を使ってください。

```yaml
backend: qemu
work_dir: /var/lib/gha-runner
gh_path: /usr/bin/gh
gh_token_file: /etc/local-actions/github-token
max_concurrent_jobs: 1
resources:
  vcpus: 8
  memory_mib: 4096
repositories:
  - repo: OWNER/REPO
    scale_set: local-linux-scale
qemu:
  base_image: /var/lib/local-actions-images/runner-linux-v1.qcow2
  firmware: /usr/share/AAVMF/AAVMF_CODE.fd
  job_timeout: 6h
```

QEMU では `resource_limits.memory_mib` で全ジョブのメモリ割り当ての合計を、`resource_limits.max_vcpus_per_vm` で1台あたりの vCPU 数を制限できます。複数 VM の合計 vCPU はオーバーコミットできます。ジョブごとのサイズを `runs-on: [local-linux-sized, cpu-12, ram-8g]` のように指定するには、リポジトリに対応する `resource_profiles` を定義します。[設定例と共有上限の仕組み](docs/qemu-resource-scheduling.md)

ホスト側に2つの systemd ユニットを配置します。最初のユニットの `enp2s0` は実際の uplink に置き換えます。この構成では systemd がネットワークを準備するため、先に `setup` を手動実行する必要はありません。

`/etc/systemd/system/local-actions-qemu-network.service`

```ini
[Unit]
Description=Isolated network for local Actions Runner VMs
Wants=network-online.target
After=network-online.target nftables.service

[Service]
Type=oneshot
ExecStart=/usr/local/sbin/local-actions-qemu-network setup gha-runner enp2s0
RemainAfterExit=yes
```

`/etc/systemd/system/local-actions-scaleset.service`

```ini
[Unit]
Description=GitHub Actions Runner Scale Sets
Requires=local-actions-qemu-network.service
After=local-actions-qemu-network.service

[Service]
Type=exec
User=gha-runner
NetworkNamespacePath=/run/netns/gha-qemu
BindReadOnlyPaths=/etc/netns/gha-qemu/resolv.conf:/etc/resolv.conf
ExecStart=/usr/local/bin/local-actions-scaleset -config /etc/local-actions/runner.yaml
ExecReload=/bin/kill -HUP $MAINPID
Restart=on-failure
RestartSec=30s
KillMode=mixed

[Install]
WantedBy=multi-user.target
```

```sh
sudo -u gha-runner /usr/local/bin/local-actions-scaleset \
  -config /etc/local-actions/runner.yaml -check-config
sudo systemctl daemon-reload
sudo systemctl enable --now local-actions-scaleset
```

ネットワークユニットはホスト起動時に名前空間を構成します。Runner の設定だけを変更するときはコントローラーを再読込します。uplink や遮断範囲を変更するときは、ジョブ完了後の保守枠でネットワークユニットの設定を更新し、ホストを再起動します。初期化に失敗するとヘルパーは作成途中の資源を取り除きます。復元に失敗した場合はログに残る保存先を確認してください。

### ネットワーク分離の確認

Mac の `smoke-network` は、VM の起動と、ゲスト内で公式 Runner を取得して実行できることを確認します。運用前に、両バックエンドで GitHub へ HTTPS で接続できることと、管理者が用意したホスト・LAN・VPN の試験先へゲストから接続できないことを別々に確認してください。拒否の試験には、ホスト側から接続できることを事前に確認した宛先を使います。Linux 側の外向きルールと Mac 側の追加遮断範囲は、それぞれのホストの経路に合わせて確認します。

## 日常の操作

### GitHub Actions Runner の更新

Scale Set は Runner の自動更新を無効にしています。更新が利用可能になってから63日以内に更新します。重大な更新では、それより早くジョブの割り当てが停止することがあります。 [GitHub の Runner 更新要件](https://docs.github.com/en/actions/reference/runners/self-hosted-runners#runner-software-updates-on-self-hosted-runners)

Mac は `tart.runner_version` にバージョン番号、`tart.runner_sha256` に同じリリースの macOS ARM64 アーカイブの SHA-256 を設定し、再読込します。Linux は公式 Runner を更新した別のベースイメージを用意し、`qemu.base_image` を新しいパスに変更して再読込します。どちらも更新後に対象の Scale Set へスモークジョブを1件流し、VM の自動削除まで確認します。 [公式 Runner のリリース](https://github.com/actions/runner/releases)

### Mac

```sh
support="$HOME/Library/Application Support/LocalActionsRunner"
target="gui/$(id -u)/com.local.actions.scalesets"
launchctl print "$target"
tail -f "$support/managed/scalesets.err.log"
```

YAML を編集したら構文と設定値を確認して、再読込します。

```sh
"$support/managed/local-actions-scaleset" \
  -config "$support/managed/runner.yaml" -check-config
launchctl kill SIGHUP "$target"
```

### Linux

```sh
systemctl status local-actions-scaleset
journalctl -u local-actions-scaleset -f
```

YAML を編集したら専用ユーザーで設定を確認し、再読込します。ユニットファイル自体を変更した場合は `systemctl daemon-reload` も行います。

```sh
sudo -u gha-runner /usr/local/bin/local-actions-scaleset \
  -config /etc/local-actions/runner.yaml -check-config
sudo systemctl reload local-actions-scaleset
```

### ログで確認する項目

再読込では旧設定の新規受付を閉じ、実行中のジョブと VM の後片付けが終わってから旧セッションを閉じます。その後、候補設定の全リポジトリで GitHub の初回ポーリングが成功するまで最大3分待ちます。ジョブがない場合も最初の応答が必要です。候補側の接続やポーリングが失敗するか、待機が時間切れになると、候補側を停止して旧設定で監視を再開します。

- `listening on scale set` は、各リポジトリで最初のポーリングが成功すると出ます。
- `provisioning a ... VM`、`reported succeeded`、`runner VM stopped and deleted` が、起動・成功・後片付けの目印です。
- `skipping completed run` は終了済みの割当を再確認して除外した記録です。`retiring runner` は Runner 個別の待機状態とジョブの割当を確認して回収した記録です。Scale Set 全体の割当数だけでは VM を停止しません。
- 候補側の受付を再開すると `configuration reloaded` が出ます。設定検査に失敗すると `configuration reload rejected`、候補側の停止後に旧設定で再開する場合は `configuration reload failed` が出ます。復旧時は各リポジトリの `listening on scale set` を確認します。
- `repositories` から外したリポジトリは、反映後に監視対象から外れます。GitHub 上の Scale Set を廃止する場合は、その名前を指定するワークフローも合わせて見直します。
- VM の起動や JIT 接続が失敗した場合は、GitHub 上で対象ジョブの状態と Runner の登録状態を確認します。再接続で個別通知が届かずジョブが待ち続ける場合は、対象ジョブに実行中の Runner がいないことを確認し、GitHub の画面からジョブを再実行します。

`-check-config` は YAML の内容を確認するコマンドです。起動に必要なパスやネットワークは起動時と再読込時に検証します。

### 強制終了後の復旧

- **Mac** は LaunchAgent のログと、設定した `work_dir/tart-home` の VM 一覧を照合します。所有を照合できる停止済みクローンは、同じリポジトリで次の VM を起動する前に削除します。旧版などの所有記録がない VM は、ジョブ専用クローンと停止状態を確認してから手動で削除します。
- **Linux** は systemd のログと `work_dir/qemu-*/` を照合します。対象の QEMU プロセスが終了し、対応するオーバーレイやソケットを使用するプロセスがないことを確認して、残ったジョブディレクトリを回収します。

## CI とリリース

GitHub ホステッドランナーの Ubuntu x64 と macOS ARM64 で、シェルの構文検査、`go vet`、競合検出付き Go テスト、ネイティブビルドを実行します。Ubuntu では Linux ARM64 のクロスビルドと QEMU ネットワークの復旧試験、macOS では Tart クローンの回収と認証分離のモック試験も行います。Tart や QEMU による実ジョブの検証は別途必要です。 [CI の設定](.github/workflows/ci.yaml)

リリースを準備するときは、GitHub の **Actions → CI とリリース準備 → Run workflow** で `main` を選び、`prepare_release` を有効にして実行します。この実行の CI が成功し、検証したコミットが引き続き `main` の先頭である場合に [tagpr](https://github.com/Songmu/tagpr/tree/v1.22.0) が日本語のリリース PR を作成または更新します。通常の push、PR、既定の手動実行では CI のみが動きます。

リリース PR の差分と CI の結果を確認してマージします。リリースを確定するときは、マージ後の `main` で `prepare_release` を再度有効にして手動実行します。CI の成功後に tagpr が `v` 付きのバージョンタグと GitHub Release を作成します。配布物は GitHub が生成するソースアーカイブです。

CI の開始から tagpr の直前までに `main` が更新されると、「リリース処理を中断しました」というエラーで終了します。Actions の **Run workflow** から最新の `main` を選び直し、`prepare_release` を有効にして新しく実行してください。以前の実行を再試行すると同じコミットが使われます。 [再実行時に使われるコミット](https://docs.github.com/en/actions/how-tos/manage-workflow-runs/re-run-workflows-and-jobs)

tagpr には標準の `GITHUB_TOKEN` を使います。リポジトリの **Settings → Actions → General → Workflow permissions** で **Allow GitHub Actions to create and approve pull requests** を許可する必要があります。リリースジョブはタグと Release の書き込み、PR の作成と更新、マージ済み PR の情報取得に必要な権限を持ちます。bot が作成・更新した PR の CI は、書き込み権限のあるユーザーによる承認が必要です。 [ワークフローの権限設定](https://docs.github.com/en/repositories/managing-your-repositorys-settings-and-features/enabling-features-for-your-repository/managing-github-actions-settings-for-a-repository#preventing-github-actions-from-creating-or-approving-pull-requests) · [bot の PR でのワークフロー起動](https://docs.github.com/en/actions/how-tos/write-workflows/choose-when-workflows-run/trigger-a-workflow#triggering-a-workflow-from-a-workflow)

## ライセンス

このプロジェクトのソースコードとドキュメントは [MIT License](LICENSE) で提供します。Tart、Softnet、QEMU、公式 GitHub Actions Runner、ゲスト OS は利用者が各配布元から取得します。同梱や再配布を行う場合は、対象バージョンの配布元の条件を確認してください。
