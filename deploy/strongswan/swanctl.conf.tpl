# deploy/strongswan/swanctl.conf.tpl
#
# Rendered by entrypoint.sh (substitutes __ACME_DOMAIN__ with $ACME_DOMAIN)
# into /etc/swanctl/swanctl.conf.
#
# Certificate material is populated by deploy/certbot/deploy-hook.sh
# (docs/containerization-migration.md §6), which splits the Let's Encrypt
# chain into an arbitrary number of PEMs:
#   /etc/swanctl/x509/cert.pem        (leaf, referenced as `certs = cert.pem` below)
#   /etc/swanctl/x509ca/le-chain-*.pem (intermediates, loaded automatically
#                                       by swanctl from x509ca/)
#   /etc/swanctl/private/privkey.pem   (leaf private key)
#
# EAP-RADIUS authentication (client -> freeradius) is configured on the
# eap-radius plugin in strongswan.conf, not here.

connections {
    ikev2-eap {
        version = 2
        local_addrs  = %any
		remote_addrs = %any
		pools = vpn-pool

        # Modern, forward-secret proposals only.
        proposals = aes256gcm16-prfsha384-ecp384,aes256-sha256-modp2048

        rekey_time  = 4h
        dpd_delay   = 30s
        send_certreq = no
        send_cert    = always

        local {
            auth  = pubkey
            certs = cert.pem
            id    = __ACME_DOMAIN__
        }

        remote {
            auth   = eap-radius
            eap_id = %any
        }

        children {
            net {
				# This deployment allocates/attributes IPv4 only.
                local_ts = 0.0.0.0/0
			esp_proposals = aes256gcm16-ecp384,aes256-sha256-modp2048
                rekey_time = 1h
                dpd_action = clear
            }
        }
    }
}

pools {
	vpn-pool {
		addrs = __VPN_PREFIX__
	}
}

# EAP-RADIUS credentials are supplied by the eap-radius plugin config
# (strongswan.conf); no client secrets are declared here.
secrets {
}
