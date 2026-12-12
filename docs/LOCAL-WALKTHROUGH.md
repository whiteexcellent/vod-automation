# İlk yerel deneme · First local run

Bu akış 0.3.2-dev kaynak kodu içindir. [Kurulumu](SETUP.md) tamamladıktan sonra izinli, kısa bir test videosu kullanın. Hesap bağlantısı ve uzak yükleme gerekmez. Üretim kurulumu, güncelleme ve imzalı sürüm kabulü açık.

## Stüdyo

1. Stüdyoda **Çekirdek bağlı** durumunu kontrol edin. Deneme modundan çıkın. **Disk alanı hesapla** bölümünde yalnızca aynı diske eklenecek verileri MiB olarak girin. Önceden indirilmiş kaynak dosyasını yeniden saymayın. Kopyalanacaksa kopyanın boyutunu ekleyin. Çıktı, vekil dosya ve geçici dosyalar birlikte yer kaplayabilir. Eksik alan gösteriliyorsa işi başlatmadan önce planı değiştirin. Sıfır hız sınırı süre tahmini vermez.
2. Dosyayı içe aktarın. Ön izlemede doğru videoyu seçin. **SHA-256 doğrula** ile yeni iş oluşturun. Kuyrukta tamamlanan işin özetini saklayın. Aynı uzunluktaki farklı içerik de doğrulamayı geçemez. Hata varsa özgün dosyayı koruyun ve bilinen sağlam kopyayı ayrı dosya olarak içe aktarın.
3. Stüdyoya dönüp klip ekleyin. Kesimden sonra Ctrl+Z ile geri alın, Ctrl+Shift+Z veya Ctrl+Y ile yineleyin. Yazı alanlarında bu tuşlar metni düzenler. Projeyi kaydedip yeniden açın. Kısa bir aralığı MP4 olarak dışa aktarın. Kuyrukta çıktı kaydını açıp süre, ses ve kare hızını kontrol edin.
4. Kuyruktaki filtreler yüklenmiş satırlara uygulanır. Bir işi bulamazsanız daha fazla kayıt yükleyin. Filtre değiştiğinde seçim sıfırlanır. En fazla 50 sıradaki işi seçip iptal edebilirsiniz. Seçimden sonra bir iş çalışmaya başlarsa listeyi yenileyin. Bağımlı işler etkilenebilir. İnceleme isteyen bir yüklemeyi yeni bir işle tekrarlamayın.
5. Kapak başlığına `{channel} · {source}`, alt başlığa `{date}` yazın. Tekrar kullanmak için önce şablonu dışa aktarın. **Başlık ve alt başlığı doldur** bölümünde değerleri girin ve sonucu ön izleyin. Doldurma kayıtlı kanaldan otomatik veri çekmez. Sohbet arşivini indirirseniz kullanıcı adları ve içerik dosyada kalır.

### Arka planda sohbet içe aktarma

Sohbet arşivinde **Arka planda içe aktar** bölümünü açın. JSONL başına 2 MiB ve 2.000 mesaj sınırı var. Bekleyen dosyaların toplamı en fazla 16 MiB ve 16 dosya olabilir. Daha büyük girdiler için doğrudan içe aktarmayı kullanın. Dosya metni geçici olarak yerel iş veritabanına yazılır. İş listesi yalnızca özet, boyut, veri kimliği ve sonuç sayılarını gösterir. İş sonuçlandığında geçici kayıt kaldırılır. Bu işlem diskteki tüm izlerin güvenli silinmesini garanti etmez.

İş sürerken iptal ederseniz alınmış mesajlar kalabilir. Beklerken uygulama kapanırsa iş veritabanında kalır. Çalışırken kesilen ve işlem süresi dolan iş incelemeye ayrılır. Önce arşivi kontrol edin. Aynı mesajı değişmeden gönderirseniz tekrar olarak sayılır. Aynı kimliğe sahip farklı içerik için önce kaynağı kontrol edin.

## First local run

Use an authorized short clip after [setup](SETUP.md). This development exercise needs no online account.

1. Check **Core online** and leave Demo. Under **Estimate disk space**, enter the additional download, proxy, output and temporary file sizes in MiB on the media drive. Include any new copy of an existing file. Resolve a shortfall before starting. This estimate cannot reserve space or predict unconstrained download speeds.
2. Import the clip. Click **Verify SHA-256** and inspect the completed job. Keep the original if the check fails. Import a known good copy separately.
3. Add a clip. Test Ctrl+Z and Ctrl+Shift+Z outside the input fields. Save, reopen and export a short MP4. Check the output duration, sound and frame rate.
4. Queue filters cover loaded rows. Load more records as needed. Changing filters clears selections. Cancel up to 50 queued jobs together. Refresh if one started before confirmation. Dependent jobs may stop. Investigate uncertain uploads before taking further action.
5. Enter `{channel} · {source}` and `{date}` in the cover headings. Export the template before using **Fill placeholders**. Provide values explicitly, render and review. Keep any exported chat file private.

### Background chat import

Choose **Background import** in the archive for JSONL files up to 2 MiB and 2,000 messages. Pending input is stored temporarily in the local job database, up to 16 files and 16 MiB total. Job listings omit the message text. Terminal cleanup removes the staging row without guaranteeing physical erasure. Use direct import for larger archives. Check the archive after interruption before resubmitting. Previously accepted messages remain and exact duplicates are counted.

## İşletim · Operations

- **Windows** · Yönetici erişimini denetlemek için çekirdek kapalıyken [admin-check](ADMIN-AUTH.md) kullanın. Veri kimliği ve korunan dizin eşleşmiyorsa durun. Yerel masaüstü uyumluluk modunu sunucu erişimi için açmayın.
- **Linux** · Follow the [offline server checks](LINUX-SERVER-SETUP.md). Verify the service account, mount and key ownership before any activation. Keep the listener private. Service activation and relay deployment need separate evidence.
- **Destek · Support** · Oturumla açılan kurulum rehberinde paylaşılacak alanları seçin. Ön izlemeyi kontrol edin. Kaydetmek veriyi bir yere göndermez. Review the selected support data before saving. Sign out to clear the preview.
- **Güncelleme · Recovery** · Preserve the current installation, key and independently verified backup. Follow [slot inspection](UPDATE-ENGINE.md) with the expected plan and trusted public key. Stop on identity or digest mismatch. Inspection does not activate the staged binary.

## Geliştirici · Developer

Run `node scripts/check-v1.mjs --all` from the repository root. For matching Go evidence, capture `go test -json -count=1 -p 1 -timeout 12m ./...` into a local ignored file and check its exit status. Pass the path to `node scripts/v1-go-evidence.mjs`. Use the same checkout throughout. Skips and unavailable platform tests are separate from passed tests. A linked test covers only its own assertions.

Build the web app before the browser checks. The authenticated test uses a disposable user and waits through a real health poll. The Studio test uses generated media. See [the validation record](V1-2026-12-12.md) for limits. Keep raw logs and data directories out of Git.
