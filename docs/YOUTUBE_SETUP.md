# Jantoo → YouTube gizli VOD kurulumu

Bu akışın hedefi, `https://kick.com/jantoo` kanalında yayın bittikten sonra erişime açılan tamamlanmış VOD'u bulmak, kaynak kalitesini koruyarak almak ve `https://www.youtube.com/@imjanto` kanalına seçilen başlık/kapakla **Gizli (`private`)** yüklemektir. Moderatör bilgisayarında OBS kaydı bulunması gerekmez. Otomatik herkese açık yayımlama bu akışın parçası değildir.

**Mevcut çalışma durumu:** Gerçek indirme, Google hesap bağlantısı ve yükleme denemeleri internet/disk kısıtı nedeniyle bekliyor. `automation_paused=true` ve `dry_run=true` korunur. Bu belge gelecekte uygulanacak kurulum adımlarını anlatır; bu adımların çalıştırıldığı veya hesabın bağlandığı anlamına gelmez. Kodun yerel kurulum ve doğrulama durumu `QA.md` dosyasında ayrıca belirtilir.

## 1. Google API ile ne yapılır?

Video ve başlık `videos.insert`, özel kapak `thumbnails.set` ile gönderilir. API isteğinde görünürlük açıkça `private` yazılır; görünürlük alanının atlanması güncel API'de `public` varsayımına yol açar. Uygulamanın yayın profili Gizli görünürlüğünü sabit tutar ve yükleme sonrası bildirilen görünürlüğü ayrıca kontrol eder. `publishAt` ile otomatik yayın takvimi oluşturulmaz.

Kaynaklar: [Video yükleme](https://developers.google.com/youtube/data/reference/rest/v3/videos/insert), [video başlığı/görünürlük/işlenme alanları](https://developers.google.com/youtube/data/reference/rest/v3/videos), [kapak yükleme](https://developers.google.com/youtube/data/reference/rest/v3/thumbnails/set).

## 2. Kanalı kim bağlamalı?

Google yetkilendirmesini hedef kanala API üzerinden erişebilen hesapla yayıncı yapmalı. Kick moderatörlüğü YouTube'a yükleme yetkisi vermez. YouTube Studio'daki davetli editor/manager erişimi de YouTube API erişimini sağlamaz; bu nedenle yalnızca Studio davetiyle otomasyon kurulmuş sayılmaz. Uygulama Google'ın onay sayfasını kullanır; yayıncının şifresini moderatöre veya sohbete vermesi gerekmez.

API anahtarı yalnızca uygun herkese açık okuma isteklerinde kullanılabilir. Video/kapak yazma ve özel video kontrolü için OAuth gerekir. Bu sıradan kanal kurulumu kullanıcı OAuth akışını kullanır; service account istisnaları YouTube içerik ortaklarının özel content-owner akışları içindir.

Kaynaklar: [YouTube yetkilendirmesi](https://developers.google.com/youtube/data/guides/authentication), [davetli kanal izinlerinin API sınırı](https://support.google.com/youtube/answer/9481328), [service account ve kanal hataları](https://developers.google.com/youtube/data/reference/rest/v3/errors).

## 3. Google Cloud hazırlığı — bağlantı için hazır olduğunda

1. [Google Cloud Console](https://console.cloud.google.com/) içinde bu uygulama için bir proje oluştur veya uygun mevcut projeyi seç.
2. API kitaplığından **YouTube Data API v3** hizmetini etkinleştir.
3. Google Auth Platform/OAuth izin ekranında uygulamayı yapılandır. Uygulama Testing durumundaysa bağlanacak yayıncı hesabını test kullanıcısı olarak ekle.
4. **Desktop app / Masaüstü uygulaması** türünde OAuth istemcisi oluştur. Yerel Windows uygulaması Google'ın sistem tarayıcısı ve loopback yönlendirme akışını kullanır.
5. İstemci JSON dosyasını projenin `client_secret.json` yoluna yerleştir veya `youtube_client_secrets` ayarını gerçek dosya yoluna bağla.

Mevcut uygulama `youtube.upload` ve `youtube.readonly` kapsamlarını kullanır: video/kapak yüklemesi ile bağlı kanal, özel video ve işlenme durumunu kontrol etmek için. Google'ın onay sayfasında istenen erişimleri yayıncı değerlendirir. OAuth token dosyası ve özel yapılandırmayı sohbete, Git'e veya kaynak paketine ekleme.

Kaynaklar: [Proje ve OAuth hazırlığı](https://developers.google.com/youtube/data/guides/authentication), [Desktop OAuth akışı](https://developers.google.com/identity/protocols/oauth2/native-app), [kanal sorgusu kapsamları](https://developers.google.com/youtube/data/reference/rest/v3/channels/list), [özel video sorgusu kapsamları](https://developers.google.com/youtube/data/reference/rest/v3/videos/list).

### Sürekli otomasyonda Testing durumu

External türünde OAuth uygulamasının yayın durumu **Testing** ise YouTube kapsamlarıyla verilen refresh token normalde **7 gün sonra sona erer**. Uzun süreli kullanım öncesi izin ekranının yayın durumu ve Google'ın ilgili doğrulama gereksinimleri gözden geçirilmelidir. Bu sorun sürekli yeniden token üreterek çözülmemelidir. Yayıncı erişimi kaldırırsa veya Google token'ı geçersiz kılarsa uygulamada yeniden hesap bağlantısı gerekir.

Kaynak: [Google refresh token sona erme koşulları](https://developers.google.com/identity/protocols/oauth2#expiration).

## 4. Yerel hedef ayarları

Proje yolu: `C:\Users\zulak\Downloads\vod-automation`.

Mevcut `config.json` içindeki ilgili alanları kontrol et; diğer kullanıcı ayarlarını koru:

```json
{
  "channel_slug": "jantoo",
  "kick_channel_url": "https://kick.com/jantoo",
  "youtube_channel_handle": "@imjanto",
  "youtube_channel_id": "",
  "youtube_client_secrets": "client_secret.json",
  "youtube_token": "token.json",
  "youtube_made_for_kids": null,
  "automation_paused": true,
  "dry_run": true,
  "privacy": "private",
  "video_reencode_policy": "preserve"
}
```

`youtube_channel_id`, aşağıdaki yetkilendirme komutunun doğruladığı gerçek kanal kimliğiyle doldurulur. `@imjanto` handle'ı ile OAuth hesabından gelen kanal kimliği ayrı ayrı kontrol edilir. Yanlış hesap/kanal seçimi mevcut token'ın yerine kabul edilmez.

`youtube_made_for_kids` yayıncı tarafından gerçek içeriğine göre açıkça `true` veya `false` seçilmelidir. Örnekteki `null`, kararın henüz verilmediğini gösterir; yükleme için yeterli değildir. Bu belge yayıncının yerine kitle seçimi yapmaz.

## 5. OAuth hesabını bağlama — şimdi çalıştırılmayacak

Genel duraklatma ağ kullanan `authorize` komutunu da kapatır. Hesap bağlama zamanı geldiğinde **ana sunucu/işleyici kapalı**, `dry_run=true` olmalıdır. Böylece Google bağlantısı için duraklatma kısa süre açılırken mevcut kuyruk arka planda çalışmaz. Çalışan bir panel/serve süreci varken aşağıdaki `resume` adımı uygulanmamalıdır.

Proje klasöründe, kurulu sanal ortam kullanılarak:

```bat
.venv\Scripts\python.exe -m vod.app --config config.json resume
.venv\Scripts\python.exe -m vod.app --config config.json authorize
.venv\Scripts\python.exe -m vod.app --config config.json pause
```

`--config` genel seçenektir ve alt komuttan **önce** yazılır. Google tarayıcı penceresinde yayıncı doğru hesabı/kanalı seçip izin verir. `authorize`, kanalı doğruladıktan sonra token'ı yapılandırılmış yerel dosyaya kaydeder ve kanal kimliğini sonuçta gösterir. Komut `config.json` içindeki `youtube_channel_id` alanını kendiliğinden doldurmaz; dönen kimlik bu alana kaydedilmelidir.

Yetkilendirme tamamlanmasa veya iptal edilse de son `pause` komutuyla duraklatma yeniden kaydedilmelidir. Ana servis bu sırada kapalı tutulur. Hesap bağlanması `dry_run` seçimini değiştirmez ve tek başına video yüklemez.

## 6. Başlık ve kapağı panelden seçme

Panelde **YouTube yükleme tercihleri** bölümünü kullan:

1. **Başlık şablonu** alanına sabit başlığı veya aşağıdaki değişkenleri kullanan bir şablonu yaz.
2. **Varsayılan kapak** alanında videodan otomatik kapak ya da **Kendi kapağımı kullan** seçeneğini seç.
3. Özel kapak için JPEG/PNG dosyasını seç, önizlemeyi kontrol et ve **Tercihleri kaydet** düğmesine bas. Dosyanın seçilmiş olmasıyla varsayılan tercih olarak kaydedilmesi ayrı adımlardır.

| Değişken | İçeriği |
| --- | --- |
| `{source_title}` | Kaynak yayın/VOD başlığı |
| `{channel}` | Kaynak Kick kanalı; bu kurulumda `jantoo` |
| `{date}` | Kaynak zamanı varsa o tarih, yoksa işin oluşturulma tarihi; Türkiye saatiyle `YYYY-MM-DD` |

Örnek: `Jantoo FiveM RP | {date} | {source_title}`. Şablon 250 karakteri aşamaz. Oluşan YouTube başlığında boşluklar düzenlenir ve başlık 100 karaktere kısaltılır; önemli bilgiyi başa koy ve önizlemeyi kontrol et. Başlıkta `<`, `>` ve kontrol karakterleri kullanılmaz. Bunların dışındaki şablon değişkenleri/biçim kodları kabul edilmez.

Her kayıt için ayrıntılar penceresinde başlık ve kapak, **ilk YouTube yüklemesi başlamadan önce** ayrıca değiştirilebilir. Bu seçim ilgili iş için genel tercihin önüne geçer. Başlamış yüklemenin başlığı/kapak seçimi korunur; aynı yükleme oturumunun farklı içerikle sürdürülmesine izin verilmez. Bu panel daha önce gönderilmiş videoların başlığını/açıklamasını YouTube'da yeniden düzenleyen bir editör değildir.

Özel kapak sınırı **bu uygulamada 2 MiB**'dir. Gerçek tek kare JPEG/PNG, en fazla 8192 piksel kenar ve toplam 16 milyon piksel kabul edilir. Seçilen görüntü baytları korunur; uygulama dosyayı sessizce küçültüp başka bir kapağa dönüştürmez. Dosya bozulmuş/değişmişse açıklayıcı hata gösterilir. 2 MiB, uygulamanın depolama/aktarım tercihidir; güncel YouTube API belgesindeki genel kapak sınırı 50 MiB, Movies kategorisi için 2 MiB'dir.

Kaynaklar: [Başlık alanının API sınırı](https://developers.google.com/youtube/data/reference/rest/v3/videos), [kapak yükleme koşulları](https://developers.google.com/youtube/data/reference/rest/v3/thumbnails/set).

## 7. Uzun VOD ve kapak için kanal özellikleri

YouTube Studio'da kanalın özellik erişimini kontrol et. Telefon doğrulaması, özel kapak yüklemeyi ve 15 dakikadan uzun videoları açan gereksinimler arasındadır. Kanal kısıtları veya günlük sınırlar erişimi etkileyebilir. Kapak reddedildiğinde uygulama mevcut video kimliğini koruyarak kapak aşamasındaki sorunu göstermelidir; bu durum videoyu yeniden yükleme gerekçesi değildir.

Kaynaklar: [Telefon doğrulaması ve açılan özellikler](https://support.google.com/youtube/answer/9722880), [kanal özellik erişimi](https://support.google.com/youtube/answer/9890437), [kapak API hataları](https://developers.google.com/youtube/data/reference/rest/v3/errors#thumbnails.set).

## 8. Yayın bittikten sonraki otomatik akış

İşlemler açıldığında kanal takibi erişilebilir tamamlanmış VOD'ları keşfeder. Kick'in yayın bitti olayı, VOD dosyasının o saniye hazır olduğunu garanti etmez. Resmî bitiş olayında yayıncı, başlık ve bitiş zamanı vardır; VOD kimliği/indirme adresi yoktur. Uygulama tamamlanmış VOD'un görünmesini bekler ve aynı kaynak kimliğini ikinci kez yeni iş olarak açmaz.

Başlık ve kapak hazırlandıktan sonra video gizli olarak yüklenir, kapak ilgili video kimliğine atanır ve YouTube işlenme/görünürlük durumu takip edilir. Yükleme kabulü, işlenmenin tamamlanması ve kapağın atanması ayrı sonuçlardır. Uzun VOD'da `preserve` kalite yolu korunur; düşük çözünürlüklü deneme fikri üretim dosyasının kalitesini düşürmez.

Kaynaklar: [Kick resmî yayın bitiş payload'ı](https://github.com/KickEngineering/KickDevDocs/blob/main/events/event-types.md#livestream-status-updated), [YouTube kesintiden devam protokolü](https://developers.google.com/youtube/data/guides/using_resumable_upload_protocol), [işlenme durumu](https://developers.google.com/youtube/data/reference/rest/v3/videos#processingDetails).

## 9. Gerçek otomasyonu açma zamanı

Bu bölüm mevcut turda uygulanmaz. İnternet/disk uygun olduğunda önce küçük örnek planı, hesap/kanal eşleşmesi, kitle seçimi, başlık ve kapak doğrulanmalıdır. Daha sonra gerçek aktarım için `dry_run=false` seçimi ve genel duraklatmanın açıkça kaldırılması gerekir. Yapılandırma değişiklikleri sunucu yeniden başlatılarak alınır; kalıcı runtime kaydı varsa dosyadaki duraklatma başlangıç değerine göre önceliklidir.

Genel devam, önceden oluşturulmuş işleri de çalıştırabilir. Son önceki kontrolde 19 alan bekleyen iş vardı; güncel kuyruk açılmadan önce görülmelidir. Kanal takibindeki mevcut arşivi alma tercihi, önceden sıraya alınmış işleri silmez veya iptal etmez. Bu belge eski işleri temizlemez, ayar değiştirmez ve bir takvim günü geldiğinde otomasyonu kendiliğinden açmaz.

Güncel test kapsamı: `QA.md`. Kısıtlı internet/disk ve sonraki küçük örnek planı: `DEVELOPMENT.md`. Kaynak/YouTube görüntü karşılaştırması: `QUALITY.md`.
