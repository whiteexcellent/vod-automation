# VOD görüntü kalitesi

## Mevcut geliştirme sınırı

6 Aralık 2026 kararıyla gerçek VOD indirme/yükleme ve model denemeleri ertelendi. Kalite doğrulamasında yalnızca küçük, yerel üretilen örnekler ve sahte servis yanıtları kullanılabilir. Daha sonraki 360p/480p kısa örnek planı `DEVELOPMENT.md` içindedir; henüz uygulanmış bir gerçek örnek indirme modu değildir. Tam yayınlar için en yüksek uygun kaynak seçimi ve `preserve` politikası değişmedi. Önceki Jantoo metadata gözlemi aşağıda tarihli olarak korunur; bu turda yeniden sorgulanmadı.

## Seçilen yaklaşım

Uzun VOD için varsayılan hedef, Kick'in sunduğu en yüksek kaliteli görüntü akışını korumaktır. Adaptör çözünürlük, FPS ve bildirilen bit hızı sırasıyla uygun biçimi seçer. İndirme sırasında yeniden kodlama, küçültme veya 60 FPS'ten 30 FPS'e dönüşüm yapılmaz. Uyumlu H.264 görüntü FFmpeg `-c:v copy` ile MP4 kapsayıcısına taşınır.

Kanal bağlantısından otomatik bulunan VOD ile elle eklenen tek VOD aynı indirme ve kalite yolunu kullanır. Bu akış için OBS kaydı gerekmez. Alınan kaynak, Kick'in erişime sunduğu sıkıştırılmış sürümdür; yayıncının yerel kaydındaki ayrıntıyı, bit hızını veya renk bilgisini geri oluşturma garantisi yoktur. Yayıncıdan yerel kayıt alınabiliyorsa isteğe bağlı ajan yolu ayrıca kullanılabilir.

FFmpeg'in akış kopyası, sıkıştırılmış görüntü paketlerini çözmeden ve yeniden kodlamadan taşır. Bu işlem yeni bir kayıplı kodlama aşaması eklemez. Kapsayıcı değiştiği için dosyanın bütününe ait hash veya toplam dosya boyutu aynı olmak zorunda değildir. Kaynak: [FFmpeg Streamcopy](https://ffmpeg.org/ffmpeg.html#Streamcopy).

## Gerçek Jantoo kaydında gözlenen kaynak

5 Aralık 2026 tarihinde yalnızca metadata ve oynatma listeleri alındı; tam video veya medya parçası indirilmedi.

Kaynak: https://kick.com/jantoo/videos/01a1bc5a-50f0-7c46-bf5a-c23a3b1cacc1

| Ölçüt | Metadata gözlemi |
| --- | --- |
| Yayıncı | jantoo |
| Erişim | Herkese açık, canlı değil |
| Süre | 8.799 saniye — 2 saat 26 dakika 39 saniye |
| En yüksek görüntü seçeneği | 1920 × 1080, 60 FPS |
| Video / ses | H.264 / AAC |
| Manifestte bildirilen toplam bit hızı | Yaklaşık 5,56 Mbps |
| Bit hızı ve süreden tahmini kaynak boyutu | Yaklaşık 6,12 GB |
| Bu sürümün indirme + hazırlama alanı kontrolü | Kaynak tahmininin 2,3 katı + 5 GB pay: yaklaşık 19,07 GB |

Bit hızı, tam dosyadan ölçülmüş ortalama değildir; manifest bilgisidir. Bu tek örneğin çözünürlüğü ve bit hızı tüm yayınlara genellenmez. Görüntüye bakılarak kalite puanı verilmedi. Daha yüksek bit hızına yeniden kodlama, bu kaynakta daha önce kaybolmuş ayrıntıyı geri getiremez.

## Uygulamadaki kontroller

1. VOD'un seçilmiş hedef kanala ait olduğu hem bağlantıdan hem adaptör metadatasından doğrulanır. Bu kurulumun hedefi `jantoo`dur; daha önce sıraya alınan bir iş kendi kaynak kanalına bağlı kalır.
2. En yüksek kaynak biçimi seçilir. İndirme boyutu, süre, çözünürlük ve FPS kontrolleri yapılır; erişilemeyen medya parçaları sessizce atlanmaz.
3. `video_reencode_policy=preserve` varsayılanı yeniden kodlama gereken kaynağı inceleme için durdurur. Otomatik daha düşük kaliteye geçmez.
4. `compatible` açıkça seçildiğinde gerekli görüntü dönüşümü H.264 CRF 18/medium ile yapılır. Tüm çözünürlüklere dayatılan sabit 12 Mbps sınırı kaldırılmıştır. HDR kaynak otomatik SDR'ye dönüştürülmez.
5. Hazırlanan her VOD parçasında çözünürlük ve nominal FPS kaynakla karşılaştırılır. Beklenmedik fark hata oluşturur.
6. `quality.json` ve panel, kaynak ile çıktının çözünürlük/FPS/codec bilgilerini, biliniyorsa video bit hızını, görüntü ve ses için copy/encode yolunu gösterir. Bilinmeyen bit hızı uydurulmaz.
7. Tamamlanmış kaynak dosyası yeniden kullanılacaksa kaynak/format kimliği, boyut ve zaman damgasına ek olarak SHA-256 doğrulanır. Aynı boyut ve tarihte kalmış bozulmuş içerik sessizce kullanılmaz.
8. Hazırlanmış VOD ve seçilen Shorts dosyaları YouTube istemcisi oluşturulmadan önce manifest ve SHA-256 ile yeniden kontrol edilir. Shorts manifesti kaynak, video ve ASS altyazısını birbirine bağlar. Commit kaydı eksik final dosyalar ve eski hash'siz manifestler korunur; otomatik güvenilir kabul edilmez.

MP4 için gerekirse yalnızca seçilen ses parçası dönüştürülebilir. Bu durum kalite raporunda `audio_mode` ile ayrılır. Dikey Shorts; kadraj, arka plan ve gömülü altyazı içerdiğinden ayrı bir yeniden kodlama işlemidir.

## Disk alanı ve devam etme

Kaynak ve hazırlanmış kopya için alan tahmini yapılır; bilinen kaynak tahmininin 2,3 katı ve yapılandırılmış boş alan payı dikkate alınır. Bu tahmin ek Shorts/AI çıktılarının her büyüklüğünü önceden kesin olarak bilmez; sonraki aşamalarda da alan kontrol edilir. Alan yetmezse medya işi `waiting_space` durumuna geçer. Sunucu yeterli alanı sonraki uygun kontrolde gördüğünde işi otomatik kuyruğa alır; bu bekleme ağ hatası deneme hakkını tüketmez.

Alan baskısı nedeniyle otomatik daha düşük çözünürlüğe, FPS'e veya bit hızına geçilmez. Kısmi indirme ve hazırlanmış çıktılar korunur; yeniden kullanımları doğrulamalara bağlıdır. Tamamlanmış videoları otomatik silen bir temizlik politikası yoktur. Büyük yayınlar için yeterli alan yine işletim gereksinimidir.

## Nasıl test edildi?

Windows'ta gerçek FFmpeg ile hareket içeren 59,94 FPS sentetik video üretildi. Kaynak ve hazırlanan MP4 çözümlenerek her görüntü karesinin özeti karşılaştırıldı: kare dizileri aynıydı. Ayrıca yanlışlıkla yarıya düşen çözünürlük veya 30 FPS'e dönüşen raporun kalite kapısından geçemediği; uyumluluk için yeniden kodlamanın açık seçim gerektirdiği ve raporda belirtildiği test edildi.

Bu kontrollü yerel test, gerçek YouTube oynatıcısındaki görüntü için garanti değildir. Üretimde her saatlerce uzun videonun tüm kareleri tekrar çözümlenerek karşılaştırılmaz; codec yolu, boyut, süre, çözünürlük ve FPS kontrolleri uygulanır.

## YouTube'da neden yine farklı görünebilir?

YouTube, yükleme sonrası önce daha düşük kalite sürümlerini sunabilir. 1080p/4K ve yüksek FPS sürümleri daha uzun sürede işlenebilir. İşlem süresi içerik uzunluğuna, çözünürlüğe, FPS'e ve hizmet yoğunluğuna bağlıdır. Google'ın önerdiği kontrol, videonun oynatıcısındaki Kalite menüsünde hedef seçeneğin görünmesidir. Kaynak: [YouTube: Low video quality after upload](https://support.google.com/youtube/answer/71674).

YouTube'un resmî yükleme önerisi kayıtla aynı FPS'i kullanmaktır. SDR 1080p için 8 Mbps (standart FPS) ve 12 Mbps (48/50/60 FPS) referansları verir. Bu değerler var olan düşük bit hızlı kaynağı gereksiz yere yeniden kodlama veya kaybolan ayrıntıyı geri getirme talimatı değildir. Kaynak: [Recommended upload encoding settings](https://support.google.com/youtube/answer/1722171).

Data API'nin genel `processingStatus` alanı, belirli bir 1080p60/1440p sürümünün veya VP9/AV1 codec'inin hazır olduğuna dair ayrı bir alan sağlamaz. Panel bu nedenle yükleme kabulü, genel işleme ve görünürlüğü ayrı tutar. 1440p'ye yapay büyütmenin belirli bir YouTube codec'ini garanti ettiği iddia edilmez. Kaynak: [YouTube Video resource](https://developers.google.com/youtube/data/reference/rest/v3/videos).

İlk gerçek YouTube denemesi, yetkili hesap bağlantısından sonra private görünürlükle yapılmalıdır. Kaynak, yerel hazırlanmış dosya ve hedef çözünürlük hazır olduktan sonraki YouTube sürümü aynı hareketli sahneler üzerinde karşılaştırılmalıdır. Bu son aşama henüz gerçekleştirilmedi.
