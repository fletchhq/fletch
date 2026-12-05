package totp

import "github.com/fletchhq/fletch/auth/totp/qr"

// QRCodeSVG renders uri, usually from URI, as an SVG QR code at error
// correction level M, titled "Scan with your authenticator app". The SVG
// holds the secret: serve it only to its owner and never cache it.
func QRCodeSVG(uri string, opts ...qr.SVGOption) (string, error) {
	c, err := qr.Encode(uri, qr.M)
	if err != nil {
		return "", err
	}
	return c.SVG(append([]qr.SVGOption{qr.WithTitle("Scan with your authenticator app")}, opts...)...), nil
}
